package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
)

// Live Telegram updates: new messages, edits and deletes. gotd's updates manager keeps the sync state in tg_state and
// tg_channel_state, so after a restart or a network drop it asks Telegram for what it missed (updates.getDifference)
// and nothing is lost while Wavelet was down.

// Chat IDs follow the Bot API numbering, with a tg: prefix: user 123 is tg:123, basic group 456 is tg:-456, and
// supergroup or channel 789 is tg:-100789.

func tgUserChat(id int64) string    { return "tg:" + strconv.FormatInt(id, 10) }
func tgGroupChat(id int64) string   { return "tg:-" + strconv.FormatInt(id, 10) }
func tgChannelChat(id int64) string { return "tg:-100" + strconv.FormatInt(id, 10) }

// tgChannelPeer is a channel's Bot API ID as a number (-100 followed by its ID), the key of its access hash.
func tgChannelPeer(id int64) int64 { return -1_000_000_000_000 - id }

func tgPeerChat(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return tgUserChat(p.UserID)
	case *tg.PeerChat:
		return tgGroupChat(p.ChatID)
	case *tg.PeerChannel:
		return tgChannelChat(p.ChannelID)
	}
	return ""
}

func tgUserName(u *tg.User) string {
	if u == nil {
		return ""
	}
	if u.Deleted {
		return "Deleted Account" // what Telegram's apps show
	}
	if name := strings.TrimSpace(u.FirstName + " " + u.LastName); name != "" {
		return name
	}
	if u.Username != "" {
		return u.Username
	}
	if u.Phone != "" {
		return "+" + u.Phone
	}
	return ""
}

// tgPeerName is a user's or chat's name, from the entities that came with an update ("" when not included).
func tgPeerName(e tg.Entities, p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return tgUserName(e.Users[p.UserID])
	case *tg.PeerChat:
		if c := e.Chats[p.ChatID]; c != nil {
			return c.Title
		}
	case *tg.PeerChannel:
		if c := e.Channels[p.ChannelID]; c != nil {
			return c.Title
		}
	}
	return ""
}

// tgMessage turns a Telegram message into a row. ok is false for messages that aren't kept (service messages such
// as "joined the group", and empty ones).
func (a *tgAccount) tgMessage(e tg.Entities, mc tg.MessageClass) (m *Message, ok bool) {
	msg, isMsg := mc.(*tg.Message)
	if !isMsg {
		return nil, false
	}
	chat := tgPeerChat(msg.PeerID)
	if chat == "" {
		return nil, false
	}
	m = &Message{Account: a.Name(), ChatJID: chat, ID: strconv.Itoa(msg.ID), FromMe: msg.Out,
		Timestamp: time.Unix(int64(msg.Date), 0).UTC(), Kind: "text", Text: msg.Message}

	// Who sent it: from_id, or (when Telegram leaves it out) the other person in a private chat, yourself for your
	// own messages, and the channel for channel posts.
	// (Fields are read directly rather than through the Get… methods, which also check flags that only decoding sets.)
	from := msg.FromID
	switch {
	case from != nil:
	case msg.Out:
		from = &tg.PeerUser{UserID: a.self.Load()}
	default:
		from = msg.PeerID
	}
	m.Sender, m.SenderName = tgPeerChat(from), tgPeerName(e, from)
	// Messages in your Saved Messages that you forwarded there don't have Out set, but they come from you.
	if u, ok := from.(*tg.PeerUser); ok && u.UserID == a.self.Load() && a.self.Load() != 0 {
		m.FromMe = true
	}
	if msg.PostAuthor != "" {
		m.SenderName = msg.PostAuthor
	}

	if msg.Media != nil {
		tgMedia(m, msg.Media)
	}
	if m.Kind == "text" && m.Text == "" {
		return nil, false
	}
	if msg.GroupedID != 0 {
		m.AlbumParent = strconv.FormatInt(msg.GroupedID, 10) // photos sent together share Telegram's grouped_id
	}
	if h, ok := msg.ReplyTo.(*tg.MessageReplyHeader); ok && h.ReplyToMsgID != 0 {
		m.QuotedID = strconv.Itoa(h.ReplyToMsgID)
	}
	m.Forwarded = !msg.FwdFrom.Zero()
	var b bin.Buffer
	if err := msg.Encode(&b); err == nil {
		m.Raw = b.Copy()
	}
	return m, true
}

// tgMedia fills in what a message's media is. The file itself is fetched when asked for.
func tgMedia(m *Message, media tg.MessageMediaClass) {
	switch x := media.(type) {
	case *tg.MessageMediaPhoto:
		m.Kind, m.MediaType, m.Mimetype = "image", "image", "image/jpeg"
	case *tg.MessageMediaDocument:
		doc, ok := x.Document.(*tg.Document)
		if !ok {
			m.Kind = "document"
			return
		}
		m.Kind, m.MediaType, m.Mimetype, m.FileLength = "document", "document", doc.MimeType, doc.Size
		for _, attr := range doc.Attributes {
			switch at := attr.(type) {
			case *tg.DocumentAttributeFilename:
				m.FileName = at.FileName
			case *tg.DocumentAttributeVideo:
				m.Kind, m.MediaType = "video", "video"
			case *tg.DocumentAttributeAudio:
				m.Kind, m.MediaType = "audio", "audio"
			case *tg.DocumentAttributeSticker:
				m.Kind, m.MediaType = "sticker", "sticker"
			}
		}
		for _, attr := range doc.Attributes { // a sticker or animation may also carry video attributes
			if _, ok := attr.(*tg.DocumentAttributeSticker); ok {
				m.Kind, m.MediaType = "sticker", "sticker"
			}
		}
	case *tg.MessageMediaGeo:
		if g, ok := x.Geo.(*tg.GeoPoint); ok {
			m.Kind, m.Text = "location", fmt.Sprintf("%f,%f", g.Lat, g.Long)
		}
	case *tg.MessageMediaGeoLive:
		if g, ok := x.Geo.(*tg.GeoPoint); ok {
			m.Kind, m.Text = "location", fmt.Sprintf("%f,%f", g.Lat, g.Long)
		}
	case *tg.MessageMediaVenue:
		m.Kind, m.Text = "location", x.Title
		if g, ok := x.Geo.(*tg.GeoPoint); ok {
			m.Text = fmt.Sprintf("%s %f,%f", x.Title, g.Lat, g.Long)
		}
	case *tg.MessageMediaContact:
		m.Kind, m.Text = "contact", strings.TrimSpace(x.FirstName+" "+x.LastName)
	case *tg.MessageMediaPoll:
		m.Kind, m.Text = "poll", x.Poll.Question.Text
	case *tg.MessageMediaWebPage, *tg.MessageMediaEmpty:
		// a link preview: the text says it all
	default:
		// Something we don't know yet: keep it, named after its type, so nothing silently disappears.
		m.Kind = "other:" + strings.TrimPrefix(media.TypeName(), "messageMedia")
	}
}

// tgChatInfo is what an update says about a chat: its name, whether it's a group, and whether it's a broadcast
// channel (kept only with TELEGRAM_CHANNELS=true).
func tgChatInfo(e tg.Entities, msg *tg.Message) (name string, group, broadcast bool) {
	switch p := msg.PeerID.(type) {
	case *tg.PeerUser:
		return tgUserName(e.Users[p.UserID]), false, false
	case *tg.PeerChat:
		return tgPeerName(e, p), true, false
	case *tg.PeerChannel:
		c := e.Channels[p.ChannelID]
		if c != nil {
			return c.Title, true, c.Broadcast
		}
		return "", true, msg.Post
	}
	return "", false, false
}

// saveTG stores a new message (live, or caught up after a restart).
func (a *tgAccount) saveTG(ctx context.Context, e tg.Entities, mc tg.MessageClass) error {
	if !a.linked.Load() {
		return nil
	}
	msg, _ := mc.(*tg.Message)
	if msg == nil {
		return nil
	}
	name, group, broadcast := tgChatInfo(e, msg)
	if broadcast && !a.tgChannels {
		return nil
	}
	m, ok := a.tgMessage(e, msg)
	if !ok {
		return nil
	}
	if err := a.store.SaveMessage(ctx, m); err != nil {
		a.lg().Errorf("Saving message %s in %s failed: %v", m.ID, m.ChatJID, err)
		return nil // a failed row must not stop the updates
	}
	_ = a.store.UpsertChat(ctx, m.Account, m.ChatJID, name, group, m.Timestamp)
	a.lg().Infof("%s %s in %s", m.Timestamp.Local().Format("15:04:05"), m.Kind, m.ChatJID)
	a.lg().Debugf("  %s from %s: %q", m.ID, m.Sender, short(m.Text))
	if m.MediaType != "" && a.autoDownload[m.ChatJID] {
		go func() {
			if _, err := a.Download(context.Background(), m.Account, m.ChatJID, m.ID); err != nil {
				a.lg().Warnf("Auto-download of %s failed: %v", m.ID, err)
			}
		}()
	}
	return nil
}

// editTG records an edited message. Telegram also sends edit updates for reactions and view counts: those leave the
// text alone and aren't marked as edits.
func (a *tgAccount) editTG(ctx context.Context, e tg.Entities, mc tg.MessageClass) error {
	if !a.linked.Load() {
		return nil
	}
	msg, _ := mc.(*tg.Message)
	if msg == nil {
		return nil
	}
	m, ok := a.tgMessage(e, msg)
	if !ok {
		return nil
	}
	old, err := a.store.GetMessage(ctx, m.Account, m.ChatJID, m.ID)
	if err != nil {
		return nil
	}
	if old == nil { // edited before we saw it (e.g. older than the history we have)
		return a.saveTG(ctx, e, msg)
	}
	if old.Text != m.Text {
		_ = a.store.EditMessage(ctx, m.Account, m.ChatJID, m.ID, m.Text)
		a.lg().Debugf("Edited %s in %s", m.ID, m.ChatJID)
	}
	return nil
}

func tgIDs(ids []int) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.Itoa(id)
	}
	return out
}

// tgUpdateHandler routes the updates Wavelet keeps.
func (a *tgAccount) tgUpdateHandler() tg.UpdateDispatcher {
	d := tg.NewUpdateDispatcher()
	d.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		return a.saveTG(ctx, e, u.Message)
	})
	d.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return a.saveTG(ctx, e, u.Message)
	})
	d.OnEditMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditMessage) error {
		return a.editTG(ctx, e, u.Message)
	})
	d.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		return a.editTG(ctx, e, u.Message)
	})
	d.OnDeleteMessages(func(ctx context.Context, e tg.Entities, u *tg.UpdateDeleteMessages) error {
		if a.linked.Load() {
			_ = a.store.DeleteMessagesByID(ctx, a.Name(), tgIDs(u.Messages))
		}
		return nil
	})
	d.OnDeleteChannelMessages(func(ctx context.Context, e tg.Entities, u *tg.UpdateDeleteChannelMessages) error {
		if a.linked.Load() {
			chat := tgChannelChat(u.ChannelID)
			for _, id := range tgIDs(u.Messages) {
				_ = a.store.DeleteMessage(ctx, a.Name(), chat, id)
			}
		}
		return nil
	})
	return d
}

// tgStateStorage keeps the updates manager's state and access hashes in the database, under the account's name (one
// account is one Telegram user, so the user ID gotd passes is not needed).
type tgStateStorage struct{ a *tgAccount }

var (
	_ updates.StateStorage        = tgStateStorage{}
	_ updates.ChannelAccessHasher = tgStateStorage{}
	_ updates.UserAccessHasher    = tgStateStorage{}
)

func (s tgStateStorage) GetState(ctx context.Context, _ int64) (updates.State, bool, error) {
	st, ok, err := s.a.store.TGState(ctx, s.a.Name())
	return updates.State{Pts: int(st.Pts), Qts: int(st.Qts), Date: int(st.Date), Seq: int(st.Seq)}, ok, err
}

func (s tgStateStorage) SetState(ctx context.Context, _ int64, st updates.State) error {
	return s.a.store.SetTGState(ctx, s.a.Name(), TGState{Pts: int64(st.Pts), Qts: int64(st.Qts), Date: int64(st.Date), Seq: int64(st.Seq)})
}

func (s tgStateStorage) set(ctx context.Context, field string, v int) error {
	return s.a.store.SetTGStateField(ctx, s.a.Name(), field, int64(v))
}

func (s tgStateStorage) SetPts(ctx context.Context, _ int64, v int) error {
	return s.set(ctx, "pts", v)
}
func (s tgStateStorage) SetQts(ctx context.Context, _ int64, v int) error {
	return s.set(ctx, "qts", v)
}
func (s tgStateStorage) SetDate(ctx context.Context, _ int64, v int) error {
	return s.set(ctx, "date", v)
}
func (s tgStateStorage) SetSeq(ctx context.Context, _ int64, v int) error {
	return s.set(ctx, "seq", v)
}

func (s tgStateStorage) SetDateSeq(ctx context.Context, _ int64, date, seq int) error {
	if err := s.set(ctx, "date", date); err != nil {
		return err
	}
	return s.set(ctx, "seq", seq)
}

func (s tgStateStorage) GetChannelPts(ctx context.Context, _, channel int64) (int, bool, error) {
	pts, ok, err := s.a.store.TGChannelPts(ctx, s.a.Name(), channel)
	return int(pts), ok, err
}

func (s tgStateStorage) SetChannelPts(ctx context.Context, _, channel int64, pts int) error {
	return s.a.store.SetTGChannelPts(ctx, s.a.Name(), channel, int64(pts))
}

func (s tgStateStorage) ForEachChannels(ctx context.Context, _ int64, f func(ctx context.Context, channel int64, pts int) error) error {
	chans, err := s.a.store.TGChannels(ctx, s.a.Name())
	if err != nil {
		return err
	}
	for ch, pts := range chans {
		if err := f(ctx, ch, int(pts)); err != nil {
			return err
		}
	}
	return nil
}

func (s tgStateStorage) SetChannelAccessHash(ctx context.Context, _, channel, hash int64) error {
	return s.a.store.SetTGAccessHash(ctx, s.a.Name(), tgChannelPeer(channel), hash)
}

func (s tgStateStorage) GetChannelAccessHash(ctx context.Context, _, channel int64) (int64, bool, error) {
	return s.a.store.TGAccessHash(ctx, s.a.Name(), tgChannelPeer(channel))
}

func (s tgStateStorage) SetUserAccessHash(ctx context.Context, _, user, hash int64) error {
	return s.a.store.SetTGAccessHash(ctx, s.a.Name(), user, hash)
}

func (s tgStateStorage) GetUserAccessHash(ctx context.Context, _, user int64) (int64, bool, error) {
	return s.a.store.TGAccessHash(ctx, s.a.Name(), user)
}
