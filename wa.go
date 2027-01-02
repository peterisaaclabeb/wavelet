package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	wastore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// waAccount is one WhatsApp number, linked (or being linked) as a device of that number.
type waAccount struct {
	*Connector
	log    waLog.Logger
	cliPtr atomic.Pointer[whatsmeow.Client]
	ctx    context.Context // cancelled when the account is removed
	cancel context.CancelFunc

	mu        sync.Mutex
	key       string // the account's name: its phone number, or "new" while linking by QR code
	pairCode  string
	pairPhone string
	lastQR    string
	pairWait  time.Time // WhatsApp rate-limited pairing codes for this number; don't ask again before this

	relinking atomic.Bool
	linking   atomic.Bool  // a link loop is running
	removed   atomic.Bool  // unlinked: ignore its events
	codesLeft atomic.Int32 // pairing codes to request automatically before pausing (unused codes count against WhatsApp's limit)
	reuploads sync.Map     // message ID → chan *events.MediaRetry: downloads waiting for the phone (see reupload)
}

// newAccountKey is the name of an account being linked by QR code (its number is known once it links).
const newAccountKey = "new"

// addWhatsApp starts managing a device. key names it until it is linked (linked devices are named by their number).
func (c *Connector) addWhatsApp(device *wastore.Device, key string) *waAccount {
	if device.ID != nil {
		key = device.ID.User
	}
	if c.base == nil {
		c.base = context.Background()
	}
	log := c.log
	if log == nil {
		log = waLog.Noop
	}
	a := &waAccount{Connector: c, key: key, log: log.Sub(key)}
	a.ctx, a.cancel = context.WithCancel(c.base)
	a.setClient(whatsmeow.NewClient(device, c.clientLog))
	if key != newAccountKey && device.ID == nil {
		a.pairPhone = key
		a.loadPairWait()
	}
	c.addAccount(a)
	return a
}

// Name is the account's phone number (or "new" while it is being linked by QR code).
func (a *waAccount) Name() string {
	if cl := a.client(); cl != nil && cl.Store.ID != nil {
		return cl.Store.ID.User
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.key
}

func (a *waAccount) Network() string { return netWhatsApp }
func (a *waAccount) Linked() bool    { return a.client().Store.ID != nil }
func (a *waAccount) Connected() bool { cl := a.client(); return cl.Store.ID != nil && cl.IsConnected() }
func (a *waAccount) stop()           { a.client().Disconnect() }

func (a *waAccount) Status() AccountStatus {
	cl := a.client()
	s := AccountStatus{Account: a.Name(), Network: netWhatsApp, Connected: cl.IsConnected(), Linked: cl.Store.ID != nil,
		PairCode: a.PairCode(), Linking: a.linking.Load()}
	if cl.Store.ID != nil {
		s.Device, s.PushName = cl.Store.ID.String(), cl.Store.PushName
	}
	a.mu.Lock()
	s.WaitingQR = !s.Linked && a.lastQR != "" && a.pairPhone == ""
	if s.WaitingQR {
		s.QR = a.lastQR
	}
	s.PairPaused = !s.Linked && s.PairCode == "" && a.pairPhone != "" && a.codesLeft.Load() <= 0
	if !s.Linked && time.Now().Before(a.pairWait) {
		s.PairRetry = a.pairWait.Format(time.RFC3339)
	}
	a.mu.Unlock()
	return s
}

// client is the account's current WhatsApp client. It is replaced (with a fresh device) after a logout.
func (a *waAccount) client() *whatsmeow.Client { return a.cliPtr.Load() }

func (a *waAccount) setClient(cl *whatsmeow.Client) {
	cl.AddEventHandler(a.handle)
	a.cliPtr.Store(cl)
}

// freshClient drops the logged-out device and starts a new, unlinked one.
func (a *waAccount) freshClient() {
	if old := a.client(); old != nil {
		old.Disconnect()
	}
	a.setClient(whatsmeow.NewClient(a.container.NewDevice(), a.clientLog))
}

// connect connects a linked account, retrying while the network is down (WhatsApp reconnects by itself after that).
func (a *waAccount) connect() {
	for a.ctx.Err() == nil {
		err := a.client().Connect()
		if err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			return
		}
		a.log.Errorf("connect: %v (trying again in 30 seconds)", err)
		select {
		case <-time.After(30 * time.Second):
		case <-a.ctx.Done():
		}
	}
}

// ---------- parsing ----------

type parsed struct {
	kind, text, mediaType, mimetype, fileName string
	fileLength                                uint64
	ctxInfo                                   *waE2E.ContextInfo
	media                                     whatsmeow.DownloadableMessage
}

// parseContent reads what a message carries. kind is "" for messages not worth keeping
// (protocol messages, reactions, key distribution only).
func parseContent(m *waE2E.Message) parsed {
	var p parsed
	if m == nil {
		return p
	}
	if inner := m.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
		return parseContent(inner)
	}
	if inner := m.GetEphemeralMessage().GetMessage(); inner != nil {
		return parseContent(inner)
	}
	if inner := m.GetViewOnceMessage().GetMessage(); inner != nil {
		return parseContent(inner)
	}
	if inner := m.GetViewOnceMessageV2().GetMessage(); inner != nil {
		return parseContent(inner)
	}
	switch {
	case m.GetConversation() != "":
		p.kind, p.text = "text", m.GetConversation()
	case m.GetExtendedTextMessage() != nil:
		x := m.GetExtendedTextMessage()
		p.kind, p.text, p.ctxInfo = "text", x.GetText(), x.GetContextInfo()
	case m.GetImageMessage() != nil:
		x := m.GetImageMessage()
		p = parsed{kind: "image", text: x.GetCaption(), mediaType: "image", mimetype: x.GetMimetype(),
			fileLength: x.GetFileLength(), ctxInfo: x.GetContextInfo(), media: x}
	case m.GetVideoMessage() != nil:
		x := m.GetVideoMessage()
		p = parsed{kind: "video", text: x.GetCaption(), mediaType: "video", mimetype: x.GetMimetype(),
			fileLength: x.GetFileLength(), ctxInfo: x.GetContextInfo(), media: x}
	case m.GetAudioMessage() != nil:
		x := m.GetAudioMessage()
		p = parsed{kind: "audio", mediaType: "audio", mimetype: x.GetMimetype(),
			fileLength: x.GetFileLength(), ctxInfo: x.GetContextInfo(), media: x}
		if x.GetPTT() { // recorded in the chat ("push to talk"), not a sent audio file
			p.kind = "voice"
		}
	case m.GetDocumentMessage() != nil:
		x := m.GetDocumentMessage()
		p = parsed{kind: "document", text: x.GetCaption(), mediaType: "document", mimetype: x.GetMimetype(),
			fileName: x.GetFileName(), fileLength: x.GetFileLength(), ctxInfo: x.GetContextInfo(), media: x}
	case m.GetStickerMessage() != nil:
		x := m.GetStickerMessage()
		p = parsed{kind: "sticker", mediaType: "sticker", mimetype: x.GetMimetype(),
			fileLength: x.GetFileLength(), ctxInfo: x.GetContextInfo(), media: x}
	case m.GetAlbumMessage() != nil:
		x := m.GetAlbumMessage()
		p.kind = "album"
		p.text = fmt.Sprintf("[album: %d photos, %d videos]", x.GetExpectedImageCount(), x.GetExpectedVideoCount())
	case m.GetContactMessage() != nil:
		p.kind, p.text = "contact", m.GetContactMessage().GetDisplayName()
	case m.GetLocationMessage() != nil:
		x := m.GetLocationMessage()
		p.kind, p.text = "location", fmt.Sprintf("%s %f,%f", x.GetName(), x.GetDegreesLatitude(), x.GetDegreesLongitude())
	case m.GetPollCreationMessage() != nil || m.GetPollCreationMessageV3() != nil:
		p.kind = "poll"
		p.text = m.GetPollCreationMessage().GetName() + m.GetPollCreationMessageV3().GetName()
	case m.GetProtocolMessage() != nil, m.GetReactionMessage() != nil, m.GetSenderKeyDistributionMessage() != nil && onlyKeyDistribution(m):
		return parsed{}
	default:
		// Something we don't know yet: keep it, named after the field that is set, so nothing silently disappears.
		p.kind = "other:" + firstField(m)
	}
	return p
}

func onlyKeyDistribution(m *waE2E.Message) bool {
	n := 0
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.Name() != "senderKeyDistributionMessage" && fd.Name() != "messageContextInfo" {
			n++
		}
		return true
	})
	return n == 0
}

func firstField(m *waE2E.Message) string {
	name := "unknown"
	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.Name() == "messageContextInfo" || fd.Name() == "senderKeyDistributionMessage" {
			return true
		}
		name = string(fd.Name())
		return false
	})
	return name
}

// ---------- events ----------

func (a *waAccount) handle(evt any) {
	if a.removed.Load() {
		return
	}
	ctx := context.Background()
	switch e := evt.(type) {
	case *events.Message:
		a.saveEvent(ctx, e, true)
	case *events.HistorySync:
		n := 0
		for _, conv := range e.Data.GetConversations() {
			chat, err := types.ParseJID(conv.GetID())
			if err != nil {
				continue
			}
			if name := conv.GetName(); name != "" {
				_ = a.store.UpsertChat(ctx, a.Name(), chat.String(), name, chat.Server == types.GroupServer, time.Time{})
			}
			for _, hm := range conv.GetMessages() {
				msg, err := a.client().ParseWebMessage(chat, hm.GetMessage())
				if err != nil {
					continue
				}
				if a.saveEvent(ctx, msg, false) {
					n++
				}
			}
		}
		a.log.Infof("History sync (%s): saved %d messages", e.Data.GetSyncType(), n)
	case *events.QR:
		a.mu.Lock()
		if len(e.Codes) > 0 {
			a.lastQR = e.Codes[0]
		}
		phone, wait := a.pairPhone, a.pairWait
		a.mu.Unlock()
		if phone != "" && a.PairCode() == "" && !a.Linked() && time.Now().After(wait) && a.codesLeft.Add(-1) >= 0 {
			go a.requestPairCode(phone)
		}
	case *events.PairSuccess:
		a.log.Infof("Linked as %s", e.ID)
		a.relinking.Store(false)
		a.mu.Lock()
		a.pairCode, a.lastQR, a.key = "", "", e.ID.User
		a.mu.Unlock()
		if len(a.Accounts()) == 1 { // chats kept by an older version while nothing was linked belong to this account
			if err := a.store.AdoptOrphans(ctx, e.ID.User); err != nil {
				a.log.Warnf("Giving older chats to %s: %v", e.ID.User, err)
			}
		}
	case *events.MediaRetry:
		a.reuploadAnswered(e)
	case *events.Connected:
		a.log.Infof("Connected")
	case *events.LoggedOut:
		a.log.Warnf("Logged out by WhatsApp (reason %v): run `wavelet link %s` to link it again, or `wavelet unlink %s` to remove it",
			e.Reason, a.Name(), a.Name())
		if !a.relinking.Swap(false) {
			go func() {
				time.Sleep(3 * time.Second)
				a.linkLoop(true)
			}()
		}
	case *events.GroupInfo:
		if e.Name != nil {
			_ = a.store.UpsertChat(ctx, a.Name(), e.JID.String(), e.Name.Name, true, time.Time{})
		}
	}
}

// saveEvent stores one message. It returns false for messages that aren't kept.
func (a *waAccount) saveEvent(ctx context.Context, e *events.Message, live bool) bool {
	chat := e.Info.Chat
	if chat == types.StatusBroadcastJID {
		return false // status updates
	}
	if e.Info.IsIncomingBroadcast() && !e.Info.IsFromMe {
		chat = e.Info.Sender.ToNonAD() // a broadcast list message belongs in the chat with its sender
	}
	chat = a.canonicalChat(ctx, chat, &e.Info)
	account := a.Name()
	m := e.Message
	if pm := m.GetProtocolMessage(); pm != nil {
		key := pm.GetKey()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			_ = a.store.EditMessage(ctx, account, chat.String(), key.GetID(), parseContent(pm.GetEditedMessage()).text)
		case waE2E.ProtocolMessage_REVOKE:
			_ = a.store.DeleteMessage(ctx, account, chat.String(), key.GetID())
		}
		return false
	}
	p := parseContent(m)
	if p.kind == "" {
		return false
	}
	raw, _ := proto.Marshal(m)
	msg := &Message{
		Account: account, ChatJID: chat.String(), ID: e.Info.ID, Sender: e.Info.Sender.ToNonAD().String(), SenderName: e.Info.PushName,
		FromMe: e.Info.IsFromMe, Timestamp: e.Info.Timestamp, Kind: p.kind, Text: p.text, MediaType: p.mediaType,
		Mimetype: p.mimetype, FileName: p.fileName, FileLength: int64(p.fileLength), Raw: raw,
		AlbumParent: m.GetMessageContextInfo().GetMessageAssociation().GetParentMessageKey().GetID(),
	}
	if ci := p.ctxInfo; ci != nil {
		msg.QuotedID, msg.Forwarded = ci.GetStanzaID(), ci.GetIsForwarded()
	}
	name := ""
	if live && a.store.ChatName(ctx, account, chat.String()) == "" { // history sync brings names itself; don't ask per message
		name = a.lookupName(ctx, chat, e.Info.PushName, e.Info.IsFromMe)
	}
	return a.received(ctx, a.log, msg, name, live)
}

// canonicalChat files direct chats under the phone-number JID (…@s.whatsapp.net) even when WhatsApp addresses them
// by their hidden "LID" (…@lid), so one person is one chat and AUTO_DOWNLOAD_CHATS entries match.
func (a *waAccount) canonicalChat(ctx context.Context, chat types.JID, info *types.MessageInfo) types.JID {
	if chat.Server != types.HiddenUserServer {
		return chat
	}
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	if alt.Server == types.DefaultUserServer {
		return alt.ToNonAD()
	}
	if cl := a.client(); cl != nil && cl.Store != nil && cl.Store.LIDs != nil {
		if pn, err := cl.Store.LIDs.GetPNForLID(ctx, chat); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD()
		}
	}
	return chat
}

func (a *waAccount) lookupName(ctx context.Context, chat types.JID, pushName string, fromMe bool) string {
	if chat.Server == types.GroupServer {
		if gi, err := a.client().GetGroupInfo(ctx, chat); err == nil {
			return gi.Name
		}
		return ""
	}
	if ct, err := a.client().Store.Contacts.GetContact(ctx, chat); err == nil && ct.Found {
		for _, n := range []string{ct.FullName, ct.FirstName, ct.PushName, ct.BusinessName} {
			if n != "" {
				return n
			}
		}
	}
	if !fromMe {
		return pushName
	}
	return ""
}

func short(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

// ---------- media and sending ----------

func (a *waAccount) fetchMedia(ctx context.Context, m *Message, f *os.File) error {
	var wm waE2E.Message
	if err := proto.Unmarshal(m.Raw, &wm); err != nil {
		return err
	}
	p := parseContent(&wm)
	if p.media == nil {
		return errNoMedia
	}
	cl := a.client()
	return fetchOrReupload(p.media, f,
		func(media whatsmeow.DownloadableMessage, f *os.File) error { return cl.DownloadToFile(ctx, media, f) },
		func(mediaKey []byte) (string, error) {
			return a.reupload(ctx, m, mediaKey, reuploadWait, cl.SendMediaRetryReceipt)
		})
}

// describeDownloadError says what a failed WhatsApp download means. Only 403/404/410 mean WhatsApp no longer has
// the file; a file that doesn't verify points at our own storage (it once meant a Docker Desktop bind mount serving
// stale reads, see Connector.download), so it must not be reported as "deleted".
func describeDownloadError(err error) error {
	switch {
	case err == nil:
		return nil
	case isMediaGone(err):
		return mark(fmt.Errorf("download failed: WhatsApp no longer has this file (old media is deleted from its servers): %w", err), errNotFound)
	case errors.Is(err, whatsmeow.ErrInvalidMediaHMAC), errors.Is(err, whatsmeow.ErrInvalidMediaSHA256),
		errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256):
		return fmt.Errorf("download failed: the file didn't verify (check the temp folder's storage): %w", err)
	}
	return fmt.Errorf("download failed: %w", err)
}

func (a *waAccount) send(ctx context.Context, chat, text string) (*Message, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return nil, err
	}
	jid = a.canonicalChat(ctx, jid, &types.MessageInfo{})
	cl := a.client()
	wm := &waE2E.Message{Conversation: proto.String(text)}
	resp, err := cl.SendMessage(ctx, jid, wm)
	if err != nil {
		return nil, err
	}
	raw, _ := proto.Marshal(wm)
	return &Message{Account: a.Name(), Network: netWhatsApp, ChatJID: jid.String(), ID: resp.ID, Sender: cl.Store.ID.ToNonAD().String(),
		FromMe: true, Timestamp: resp.Timestamp, Kind: "text", Text: text, Raw: raw}, nil
}

// ---------- linking ----------

// Link starts linking a WhatsApp number (or, without one, a QR code shown in the logs). It reuses an account that is
// already being linked with that number, and refuses one that is linked.
func (c *Connector) Link(phone string) (Account, error) {
	phone = accountName(phone)
	if phone == "" {
		phone = c.defaultPhone
		if a, err := c.Account(phone); phone != "" && err == nil && a.Linked() {
			phone = "" // PAIR_PHONE is linked already: a QR code links another number
		}
	}
	if phone != "" && !phoneRe.MatchString(phone) {
		return nil, fmt.Errorf("%q isn't a phone number: use the country code and number, digits only (e.g. 447700900123)", phone)
	}
	return c.link(phone)
}

// LinkQR starts linking a WhatsApp number by QR code, whatever PAIR_PHONE says.
func (c *Connector) LinkQR() (Account, error) { return c.link("") }

func (c *Connector) link(phone string) (Account, error) {
	key := first(phone, newAccountKey)
	var a *waAccount
	for _, x := range c.Accounts() {
		if x.Name() == key {
			if x.Linked() {
				return nil, mark(fmt.Errorf("%s is already linked (use relink to link it again)", key), errConflict)
			}
			a, _ = x.(*waAccount)
			break
		}
	}
	if a == nil {
		// Turn a waiting QR-code account into this number's, rather than keep two devices waiting.
		if q, _ := c.Account(newAccountKey); phone != "" && q != nil && !q.Linked() {
			a, _ = q.(*waAccount)
		}
		if a != nil {
			a.mu.Lock()
			a.key = phone
			a.mu.Unlock()
		} else {
			a = c.addWhatsApp(c.container.NewDevice(), key)
		}
	}
	a.SetPairPhone(phone)
	c.background(func() { a.linkLoop(false) })
	return a, nil
}

// unlink logs the device out of WhatsApp (it leaves Linked devices on the phone) and stops it.
func (a *waAccount) unlink(ctx context.Context) (string, error) {
	a.removed.Store(true)
	a.cancel()
	warning := ""
	cl := a.client()
	if cl.Store.ID != nil {
		if err := cl.Logout(ctx); err != nil {
			// Not connected: forget the device here anyway; the phone drops it after a while, or remove it there.
			cl.Disconnect()
			if derr := cl.Store.Delete(ctx); derr != nil {
				a.removed.Store(false)
				return "", fmt.Errorf("logging out failed (%v) and so did removing it here: %w", err, derr)
			}
			warning = "WhatsApp couldn't be told (" + err.Error() + "): also remove it on the phone under Linked devices"
		}
	}
	cl.Disconnect()
	a.log.Infof("Unlinked")
	return warning, nil
}

// SetPairPhone changes the number used for pairing codes and asks for a fresh code.
func (a *waAccount) SetPairPhone(phone string) {
	phone = accountName(phone)
	a.mu.Lock()
	a.pairPhone, a.pairCode = phone, ""
	a.mu.Unlock()
	a.loadPairWait()
	a.mu.Lock()
	hasQR := a.lastQR != ""
	limited := time.Now().Before(a.pairWait) // asked again later, when a new QR arrives after the wait
	a.codesLeft.Store(codesPerLink)
	a.mu.Unlock()
	if phone != "" && hasQR && !limited && a.client().IsConnected() && a.codesLeft.Add(-1) >= 0 {
		go a.requestPairCode(phone)
	}
}

// loadPairWait reads how long WhatsApp asked this number to wait for pairing codes (remembered across restarts).
func (a *waAccount) loadPairWait() {
	a.mu.Lock()
	phone := a.pairPhone
	a.mu.Unlock()
	if phone == "" {
		return
	}
	saved, _ := a.store.GetState(context.Background(), "pair_wait:"+phone) // none: no wait
	if t, err := time.Parse(time.RFC3339, saved); err == nil {
		a.mu.Lock()
		if t.After(a.pairWait) {
			a.pairWait = t
		}
		a.mu.Unlock()
	}
}

// Relink logs this device out of WhatsApp and starts linking the same number again.
func (a *waAccount) Relink(ctx context.Context) error {
	a.relinking.Store(true)
	if name := a.Name(); name != newAccountKey {
		a.SetPairPhone(name)
	}
	if a.Linked() {
		if err := a.client().Logout(ctx); err != nil {
			a.relinking.Store(false)
			return err
		}
	}
	a.background(func() { a.linkLoop(true) })
	return nil
}

func (a *waAccount) phone() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairPhone
}

func (a *waAccount) PairCode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairCode
}

const pairBackoff = 20 * time.Minute

// codesPerLink is how many pairing codes one link attempt asks for (each lasts ~2.5 minutes) before pausing until
// `wavelet link` is run again. Codes are only asked for after link/relink, never on their own: asking for codes
// nobody types soon gets the number rate-limited by WhatsApp.
const codesPerLink = 4

// waHistoryBatch is the most messages one on-demand history request asks the phone for.
const waHistoryBatch = 50

// fetchOlder asks the phone for messages of chat older than oldest. They arrive later, as a history sync, and are
// stored then. WhatsApp only sends history older than a message the device has.
func (a *waAccount) fetchOlder(ctx context.Context, chat string, oldest *Message, count int) (HistoryResult, error) {
	if oldest == nil {
		return HistoryResult{}, errors.New("no message of this chat is stored yet: WhatsApp only sends history older than a message Wavelet has")
	}
	jid, err := types.ParseJID(chat)
	if err != nil {
		return HistoryResult{}, err
	}
	count = min(count, waHistoryBatch)
	info := &types.MessageInfo{MessageSource: types.MessageSource{Chat: jid, IsFromMe: oldest.FromMe}, ID: oldest.ID,
		Timestamp: oldest.Timestamp}
	cl := a.client()
	if _, err := cl.SendPeerMessage(ctx, cl.BuildHistorySyncRequest(info, count)); err != nil {
		return HistoryResult{}, fmt.Errorf("asking the phone for older messages: %w", err)
	}
	a.log.Infof("Asked the phone for %d messages of %s older than %s", count, chat, oldest.ID)
	return HistoryResult{Requested: count}, nil
}

// isRateLimited tells WhatsApp's "too many requests" answer (429) apart from other errors. (Looking for "429" in
// the text would also match a phone number or a message ID.)
func isRateLimited(err error) bool {
	var iq *whatsmeow.IQError
	return errors.As(err, &iq) && iq.Code == 429
}

func (a *waAccount) requestPairCode(phone string) {
	code, err := a.client().PairPhone(context.Background(), phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	ctx := context.Background()
	if err != nil {
		if isRateLimited(err) {
			// Asking again makes the limit last longer: wait before the next request.
			// Each refusal doubles the wait (20 min, 40, 80… up to 6 hours). Remembered across restarts:
			// asking again right after a restart would extend the limit.
			wait := pairBackoff
			last, _ := a.store.GetState(ctx, "pair_backoff:"+phone) // none: the first wait
			if d, err := time.ParseDuration(last); err == nil {
				wait = min(2*d, 6*time.Hour)
			}
			a.mu.Lock()
			a.pairWait = time.Now().Add(wait)
			until := a.pairWait
			a.mu.Unlock()
			_ = a.store.SetState(ctx, "pair_wait:"+phone, until.Format(time.RFC3339))
			_ = a.store.SetState(ctx, "pair_backoff:"+phone, wait.String())
			a.log.Warnf("WhatsApp is limiting pairing codes for %s; trying again after %s", phone, until.Format("15:04"))
			return
		}
		a.log.Errorf("Pairing code request failed: %v", err)
		return
	}
	_ = a.store.SetState(ctx, "pair_backoff:"+phone, "") // the limit is over
	a.mu.Lock()
	a.pairCode = code
	a.mu.Unlock()
	a.log.Infof("Pairing code ready: on the phone open WhatsApp > Linked devices > Link a device > Link with phone number, and enter %s", code)
}

func parseRecipient(to string) (types.JID, error) {
	to = strings.TrimSpace(to)
	if strings.Contains(to, "@") {
		return types.ParseJID(to)
	}
	// A phone number as people write it: "+44 7700 900-123", "(020) 7946 0958" with the country code.
	digits := strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9':
			return r
		case r == '+' || r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
			return -1
		}
		return 'x'
	}, to)
	switch {
	case digits == "":
		return types.JID{}, errors.New("no recipient")
	case strings.Contains(digits, "x"):
		return types.JID{}, fmt.Errorf("%q is not a phone number or WhatsApp JID", to)
	}
	return types.NewJID(digits, types.DefaultUserServer), nil
}

// waSendable checks that chat is a person or a group, and returns its JID without a device. Anything else is refused:
// status@broadcast, for one, would post a status to all your contacts.
func waSendable(chat string) (string, error) {
	jid, err := types.ParseJID(chat)
	if err != nil {
		return "", err
	}
	switch jid.Server {
	case types.DefaultUserServer:
		if !phoneRe.MatchString(jid.User) {
			return "", fmt.Errorf("%q isn't a phone number with its country code (e.g. 447700900123)", jid.User)
		}
		return jid.ToNonAD().String(), nil
	case types.GroupServer, types.HiddenUserServer:
		if jid.User != "" {
			return jid.ToNonAD().String(), nil
		}
	}
	return "", fmt.Errorf("can't send to %s: only to people and groups", chat)
}

// linkLoop keeps offering a fresh pairing code (or QR) until the phone links this device.
// A code lasts about 2.5 minutes; after a timeout we reconnect and get a new one.
// fresh = start from a new device (after a logout, the old one can't be used again).
func (a *waAccount) linkLoop(fresh bool) {
	if !a.linking.CompareAndSwap(false, true) {
		return // already linking
	}
	defer a.linking.Store(false)
	if fresh {
		a.freshClient()
	}
	ctx := a.ctx
	for ctx.Err() == nil && !a.Linked() {
		qr, err := a.client().GetQRChannel(ctx)
		if err != nil {
			a.log.Errorf("linking: %v", err)
			return
		}
		a.mu.Lock()
		a.pairCode, a.lastQR = "", ""
		a.mu.Unlock()
		if err := a.client().Connect(); err != nil {
			a.log.Errorf("connect: %v", err)
			select {
			case <-time.After(10 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		result := ""
	wait:
		for {
			select {
			case item, ok := <-qr:
				if !ok {
					break wait
				}
				if item.Event == "code" {
					a.mu.Lock()
					a.lastQR = item.Code // each code works for only 20 to 60 seconds
					a.mu.Unlock()
					if a.phone() == "" {
						a.log.Infof("Not linked yet. Scan this QR in WhatsApp > Linked devices > Link a device:")
						qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
					}
					continue
				}
				result = item.Event
				a.log.Infof("Linking: %s", item.Event)
			case <-time.After(4 * time.Minute):
				// The connection can drop without the QR channel ever closing (seen after a network outage).
				a.log.Warnf("Linking: no answer from WhatsApp for 4 minutes; reconnecting")
				break wait
			case <-ctx.Done():
				a.client().Disconnect()
				return
			}
		}
		if result == "success" {
			return
		}
		a.client().Disconnect()
		time.Sleep(2 * time.Second)
	}
}
