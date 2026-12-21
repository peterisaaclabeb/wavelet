package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"wavelet/internal/media"
	"wavelet/internal/queue"
	"wavelet/internal/transcribe"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/sync/singleflight"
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

	// send sends text to chat (already checked against SEND_ALLOW) and returns the message it became (the connector
	// stores it).
	send(ctx context.Context, chat, text string) (*Message, error)
	// fetchMedia writes the media of m (a message with a media type) to f.
	fetchMedia(ctx context.Context, m *Message, f *os.File) error
	// fetchOlder gets up to count messages of chat older than oldest (nil: the latest ones) and stores them.
	fetchOlder(ctx context.Context, chat string, oldest *Message, count int) (HistoryResult, error)
	// unlink logs the account out of its network and stops it; the Connector then forgets it.
	// The warning says what couldn't be done (the account is still removed here).
	unlink(ctx context.Context) (warning string, err error)
	// stop disconnects at shutdown.
	stop()
}

// Connector runs every account and holds what they share: the database, settings and media folder.
type Connector struct {
	base                          context.Context // ends when the server stops
	store                         *Store
	log                           waLog.Logger
	dbName                        string // "PostgreSQL" or "SQLite"
	deviceName                    string // DEVICE_NAME
	tokenRequired                 bool   // API_TOKEN is set
	media                         media.Dir
	listsMu                       sync.RWMutex       // guards the two lists below, which can change while running (see settings.go)
	sendAllow                     map[string]bool    // chats we may send to (from any account); empty = nobody
	autoDownload                  map[string]bool    // chats whose media is downloaded as it arrives (in any account)
	envSendAllow, envAutoDownload map[string]bool    // the lists in wavelet.env, for a reset…
	envKept                       bool               // …once kept
	startLoop                     func(loop func())  // starts an account's connection loop (nil: in a goroutine; tests: not at all)
	downloads                     singleflight.Group // by mediaKey: one fetch for callers asking at once

	// Voice-note transcription (off while transcriber is nil)
	transcriber    *transcribe.Client
	transcribeAuto bool                 // TRANSCRIBE_AUTO: transcribe new voice notes as they arrive
	transcribeJobs *queue.Queue[msgRef] // new voice notes waiting (nil: not transcribing them)
	downloadJobs   *queue.Queue[msgRef] // new media of AUTO_DOWNLOAD_CHATS waiting (nil: none)
	transcriptions singleflight.Group   // by mediaKey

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

var phoneRe = regexp.MustCompile(`^[1-9][0-9]{6,14}$`)

// Account finds an account by name. An empty name means the only account, and is refused when there are several.
func (c *Connector) Account(name string) (Account, error) {
	name = accountName(name)
	list := c.Accounts()
	if name == "" {
		if len(list) == 1 {
			return list[0], nil
		}
		if len(list) == 0 {
			return nil, mark(errors.New("no accounts yet: link one first"), errNoAccount)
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
		return nil, mark(fmt.Errorf("not connected to %s (no linked account)", networkLabel(network)), errNotConnected)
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
	if !c.mayMessage(chat) {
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
		return nil, mark(fmt.Errorf("account %s is not connected to %s", a.Name(), networkLabel(network)), errNotConnected)
	}
	m, err := a.send(ctx, chat, text)
	if err != nil {
		return nil, err
	}
	c.sent(ctx, c.logger().Sub(a.Name()), m)
	return m, nil
}

// ---------- media ----------

// Download saves a message's media in the media folder (once; see media.RelPath) and returns its host path.
// account and chat narrow the message down ("" = any).
func (c *Connector) Download(ctx context.Context, account, chat, id string) (string, error) {
	rel, err := c.download(ctx, account, chat, id)
	if err != nil {
		return "", err
	}
	return c.media.HostPath(rel), nil
}

// download is Download returning the file's path inside the media folder. Callers asking for the same media at
// once share one fetch.
func (c *Connector) download(ctx context.Context, account, chat, id string) (string, error) {
	m, err := c.store.GetMessage(ctx, accountName(account), chat, id)
	if err != nil {
		return "", err
	}
	if m == nil {
		return "", mark(fmt.Errorf("message %s not found", id), errNotFound)
	}
	rel, err, _ := c.downloads.Do(media.Key(m), func() (any, error) {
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
	if !c.media.Has(rel) {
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
		return "", mark(fmt.Errorf("not connected to %s (no linked account is connected)", networkLabel(networkOf(m.Account))), errNotConnected)
	}
	rel := media.RelPath(m)
	if err := c.media.Save(rel, func(scratch *os.File) error { return a.fetchMedia(ctx, m, scratch) }); err != nil {
		return "", err
	}
	if err := c.store.SetMediaPath(ctx, m.Account, m.ChatJID, m.ID, rel); err != nil {
		return "", err
	}
	return rel, nil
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

// background starts an account's connection loop.
func (c *Connector) background(loop func()) {
	if c.startLoop != nil {
		c.startLoop(loop)
		return
	}
	go loop()
}

// stop disconnects every account and waits for their loops and the background work to finish.
func (c *Connector) stop() {
	accounts := c.Accounts()
	for _, a := range accounts {
		a.stop()
	}
	for _, a := range accounts {
		if t, ok := a.(*tgAccount); ok {
			t.waitStopped()
		}
	}
	c.waitWorkers()
}
