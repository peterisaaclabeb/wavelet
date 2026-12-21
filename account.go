package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/sync/singleflight"
)

// Networks an account can be on.
const (
	netWhatsApp = "whatsapp"
	netTelegram = "telegram"
)

// Account is one linked (or being linked) account on a messaging network. The Connector holds what accounts
// share and does the network-neutral work (choosing an account, SEND_ALLOW, the media folder); an Account
// does what only its network can.
type Account interface {
	Name() string    // unique across networks: "447700900456" (WhatsApp), "tg:447700900456" (Telegram)
	Network() string // netWhatsApp, netTelegram
	Linked() bool
	Connected() bool
	Status() AccountStatus
	Relink(ctx context.Context) error

	// send sends text to chat (already checked against SEND_ALLOW) and returns the stored message.
	send(ctx context.Context, chat, text string) (*Message, error)
	// fetchMedia writes the media of m (a message with a media type) to f.
	fetchMedia(ctx context.Context, m *Message, f *os.File) error
	// unlink logs the account out of its network and stops it; the Connector then forgets it.
	// The warning says what couldn't be done (the account is still removed here).
	unlink(ctx context.Context) (warning string, err error)
	// stop disconnects at shutdown.
	stop()
}

// Connector runs every account and holds what they share: the database, settings and media folder.
type Connector struct {
	base          context.Context // ends when the server stops
	store         *Store
	log           waLog.Logger
	dbName        string             // "PostgreSQL" or "SQLite"
	deviceName    string             // DEVICE_NAME
	tokenRequired bool               // API_TOKEN is set
	mediaDir      string             // inside the container
	hostMediaDir  string             // the same folder as the host sees it (returned to callers)
	sendAllow     map[string]bool    // chats we may send to (from any account); empty = nobody
	autoDownload  map[string]bool    // chats whose media is downloaded as it arrives (in any account)
	offline       bool               // tests: never connect to a network
	downloads     singleflight.Group // by mediaKey: one fetch for callers asking at once

	// Voice-note transcription (off while transcriber is nil)
	transcriber     *transcriber
	transcribeAuto  bool               // TRANSCRIBE_AUTO: transcribe new voice notes as they arrive
	transcribeQueue chan transcribeJob // new voice notes waiting
	transcriptions  singleflight.Group // by mediaKey

	// WhatsApp
	container    *sqlstore.Container // WhatsApp's keys and sessions, one device per account
	clientLog    waLog.Logger
	defaultPhone string // PAIR_PHONE: the number `link` uses when none is given

	// Telegram (off while tgAPIID is 0)
	tgAPIID    int
	tgAPIHash  string
	tgChannels bool // TELEGRAM_CHANNELS: also keep broadcast channels' posts
	tgHistory  int  // TELEGRAM_HISTORY: messages fetched per chat after logging in

	amu      sync.Mutex
	accounts []Account
}

var errNoAccount = errors.New("no such account (see GET /api/accounts)")

func (c *Connector) addAccount(a Account) {
	c.amu.Lock()
	c.accounts = append(c.accounts, a)
	c.amu.Unlock()
}

func (c *Connector) removeAccount(a Account) {
	c.amu.Lock()
	c.accounts = slices.DeleteFunc(c.accounts, func(x Account) bool { return x == a })
	c.amu.Unlock()
}

// Accounts lists the accounts, linked ones first, then by name.
func (c *Connector) Accounts() []Account {
	c.amu.Lock()
	list := slices.Clone(c.accounts)
	c.amu.Unlock()
	slices.SortStableFunc(list, func(x, y Account) int {
		if lx, ly := x.Linked(), y.Linked(); lx != ly {
			if lx {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Name(), y.Name())
	})
	return list
}

// accountName reads an account as people write it: "+44 7700 900456", "447700900456" or a JID for WhatsApp,
// "tg:+44 7700 900456" for Telegram.
func accountName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 3 && strings.EqualFold(s[:3], "tg:") {
		return "tg:" + accountName(s[3:])
	}
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimPrefix(strings.NewReplacer(" ", "", "-", "").Replace(s), "+")
}

var phoneRe = regexp.MustCompile(`^[1-9][0-9]{6,14}$`)

// networkOf tells which network an account or chat name belongs to.
func networkOf(name string) string {
	if strings.HasPrefix(name, "tg:") {
		return netTelegram
	}
	return netWhatsApp
}

func networkLabel(network string) string {
	if network == netTelegram {
		return "Telegram"
	}
	return "WhatsApp"
}

// Account finds an account by name. An empty name means the only account, and is refused when there are several.
func (c *Connector) Account(name string) (Account, error) {
	name = accountName(name)
	list := c.Accounts()
	if name == "" {
		if len(list) == 1 {
			return list[0], nil
		}
		if len(list) == 0 {
			return nil, errors.New("no accounts yet: link one first")
		}
		names := make([]string, len(list))
		for i, a := range list {
			names[i] = a.Name()
		}
		return nil, fmt.Errorf("there are several accounts (%s): say which one", strings.Join(names, ", "))
	}
	for _, a := range list {
		if a.Name() == name {
			return a, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errNoAccount, name)
}

// sendingAccount picks the account to send from: the one named, or the only linked one on the network.
func (c *Connector) sendingAccount(name, network string) (Account, error) {
	if name != "" {
		a, err := c.Account(name)
		if err == nil && a.Network() != network {
			return nil, fmt.Errorf("account %s is on %s, but the chat is on %s", a.Name(), networkLabel(a.Network()), networkLabel(network))
		}
		return a, err
	}
	var linked []Account
	for _, a := range c.Accounts() {
		if a.Linked() && a.Network() == network {
			linked = append(linked, a)
		}
	}
	switch len(linked) {
	case 0:
		return nil, fmt.Errorf("not connected to %s (no linked account)", networkLabel(network))
	case 1:
		return linked[0], nil
	}
	return nil, errors.New("several accounts are linked: say which one to send from (account)")
}

// Unlink logs an account out of its network and stops managing it. Its chats and messages stay in the database.
// It returns a warning when the network couldn't be told.
func (c *Connector) Unlink(ctx context.Context, name string) (string, error) {
	if accountName(name) == "" {
		return "", errors.New("say which account to unlink")
	}
	a, err := c.Account(name)
	if err != nil {
		return "", err
	}
	warning, err := a.unlink(ctx)
	if err != nil {
		return "", err
	}
	c.removeAccount(a)
	return warning, nil
}

// ---------- sending ----------

var errNotAllowed = errors.New("sending to this chat is not allowed (SEND_ALLOW)")

// normalizeChat reads a recipient as people write it and returns its network and stored chat ID.
func normalizeChat(to string) (network, chat string, err error) {
	if t := strings.TrimSpace(to); len(t) >= 3 && strings.EqualFold(t[:3], "tg:") {
		chat, err := tgNormalizeChat(t)
		return netTelegram, chat, err
	}
	jid, err := parseRecipient(to)
	if err != nil {
		return "", "", err
	}
	return netWhatsApp, jid.String(), nil
}

// Send sends a text from account ("" = the only linked account on the chat's network) to a chat in SEND_ALLOW.
func (c *Connector) Send(ctx context.Context, account, to, text string) (*Message, error) {
	network, chat, err := normalizeChat(to)
	if err != nil {
		return nil, err
	}
	if !c.sendAllow[chat] {
		return nil, errNotAllowed
	}
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("empty message")
	}
	a, err := c.sendingAccount(accountName(account), network)
	if err != nil {
		return nil, err
	}
	if !a.Connected() {
		return nil, fmt.Errorf("account %s is not connected to %s", a.Name(), networkLabel(network))
	}
	return a.send(ctx, chat, text)
}

// ---------- media ----------

var errNoMedia = errors.New("this message has no downloadable media")

// Download saves a message's media as <mediaDir>/<chat>/<message id>.<ext> (once) and returns the host path.
// account and chat narrow the message down ("" = any).
func (c *Connector) Download(ctx context.Context, account, chat, id string) (string, error) {
	rel, err := c.download(ctx, account, chat, id)
	if err != nil {
		return "", err
	}
	return c.hostPath(rel), nil
}

// download is Download returning the file's path inside the media folder. Callers asking for the same media at
// once share one fetch.
func (c *Connector) download(ctx context.Context, account, chat, id string) (string, error) {
	m, err := c.store.GetMessage(ctx, accountName(account), chat, id)
	if err != nil {
		return "", err
	}
	if m == nil {
		return "", fmt.Errorf("message %s not found", id)
	}
	rel, err, _ := c.downloads.Do(mediaKey(m), func() (any, error) {
		if rel := c.storedMedia(ctx, m); rel != "" {
			return rel, nil
		}
		return c.fetchToMediaDir(ctx, m)
	})
	if err != nil {
		return "", err
	}
	return rel.(string), nil
}

// storedMedia is the path of m's media if it is already in the media folder ("" if not). A WhatsApp message
// another account downloaded counts, and is recorded on m's copy too.
func (c *Connector) storedMedia(ctx context.Context, m *Message) string {
	rel := ""
	if now, _ := c.store.GetMessage(ctx, m.Account, m.ChatJID, m.ID); now != nil {
		rel = now.MediaPath // perhaps set since m was read
	}
	if rel == "" && m.Network == netWhatsApp {
		if other, _ := c.store.GetMessage(ctx, "", m.ChatJID, m.ID); other != nil {
			rel = other.MediaPath
		}
	}
	if rel == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(c.mediaDir, rel)); err != nil {
		return "" // deleted from the folder: fetch it again
	}
	_ = c.store.SetMediaPath(ctx, m.Account, m.ChatJID, m.ID, rel)
	return rel
}

// fetchToMediaDir downloads m's media from its network into the media folder and records it.
func (c *Connector) fetchToMediaDir(ctx context.Context, m *Message) (string, error) {
	if m.MediaType == "" {
		return "", errNoMedia
	}
	a := c.downloader(m.Account)
	if a == nil {
		return "", fmt.Errorf("not connected to %s (no linked account is connected)", networkLabel(networkOf(m.Account)))
	}
	rel := mediaPath(m)
	full := filepath.Join(c.mediaDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	// Stream to a temp file, so large files don't sit in memory. It is in the system temp folder, not the media
	// folder: WhatsApp's download truncates the file and reads it back, which a Docker Desktop bind mount of a
	// Windows folder serves stale (every check then fails with "invalid media hmac").
	tmp, err := os.CreateTemp("", "wavelet-download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	err = a.fetchMedia(ctx, m, tmp)
	if err == nil {
		err = copyInto(tmp, full)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if err := c.store.SetMediaPath(ctx, m.Account, m.ChatJID, m.ID, rel); err != nil {
		return "", err
	}
	return rel, nil
}

// mediaKey names a message's media: one file per WhatsApp message whichever account saw it, one per account's copy
// on Telegram (see sameMessage).
func mediaKey(m *Message) string {
	if m.Network == netWhatsApp {
		return m.ChatJID + "/" + m.ID
	}
	return m.Account + "/" + m.ChatJID + "/" + m.ID
}

// mediaPath is where a message's media is saved, inside the media folder: <chat>/<id>.<ext> for WhatsApp,
// <account>/<chat>/<id>.<ext> for Telegram, whose message IDs repeat across accounts.
func mediaPath(m *Message) string {
	name := safe(m.ID) + extFor(m.Mimetype, m.FileName, m.MediaType)
	if m.Network == netWhatsApp {
		return filepath.ToSlash(filepath.Join(safe(m.ChatJID), name))
	}
	return filepath.ToSlash(filepath.Join(safe(m.Account), safe(m.ChatJID), name))
}

// copyInto copies src (from its start) to path through a temp file and a rename, so a half-written file never
// appears there.
func copyInto(src *os.File, path string) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	dst, err := os.CreateTemp(filepath.Dir(path), ".download-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(dst.Name(), path)
	}
	if err != nil {
		os.Remove(dst.Name())
	}
	return err
}

// downloader picks an account to fetch media with: the one that received the message if it is connected,
// else any connected account on the same network (a WhatsApp message carries its own keys).
func (c *Connector) downloader(account string) Account {
	var other Account
	for _, a := range c.Accounts() {
		if !a.Connected() || a.Network() != networkOf(account) {
			continue
		}
		if a.Name() == account {
			return a
		}
		if other == nil && a.Network() == netWhatsApp {
			other = a
		}
	}
	return other
}

func (c *Connector) hostPath(rel string) string {
	if c.hostMediaDir == "" {
		return filepath.Join(c.mediaDir, rel)
	}
	if strings.Contains(c.hostMediaDir, `\`) { // a Windows host folder
		return strings.TrimRight(c.hostMediaDir, `\`) + `\` + strings.ReplaceAll(rel, "/", `\`)
	}
	return strings.TrimRight(c.hostMediaDir, "/") + "/" + rel
}

func safe(s string) string {
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
			return '_'
		}
		return r
	}, s)
}

func extFor(mimetype, fileName, mediaType string) string {
	if e := filepath.Ext(fileName); e != "" {
		return e
	}
	base := strings.TrimSpace(strings.Split(mimetype, ";")[0])
	switch base {
	case "image/jpeg":
		return ".jpg"
	case "audio/ogg":
		return ".ogg"
	case "video/mp4":
		return ".mp4"
	case "image/webp":
		return ".webp"
	}
	if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
		return exts[0]
	}
	return map[string]string{"image": ".jpg", "video": ".mp4", "audio": ".ogg", "sticker": ".webp"}[mediaType]
}
