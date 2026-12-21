package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

// fakeAccount is an Account that never touches a network: it serves media from a function and records sends.
type fakeAccount struct {
	name, network string
	fetch         func(ctx context.Context, m *Message, f *os.File) error
	fetches       atomic.Int32

	mu       sync.Mutex
	sent     []string // "chat: text"
	relinked int
	unlinked bool
	history  []string // fetchOlder calls: "chat before \"id\": count"
}

func (a *fakeAccount) Name() string    { return a.name }
func (a *fakeAccount) Network() string { return a.network }
func (a *fakeAccount) Linked() bool    { return true }
func (a *fakeAccount) Connected() bool { return true }
func (a *fakeAccount) Status() AccountStatus {
	return AccountStatus{Account: a.name, Network: a.network, Linked: true, Connected: true}
}
func (a *fakeAccount) stop() {}

func (a *fakeAccount) fetchOlder(_ context.Context, chat string, oldest *Message, count int) (HistoryResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	from := ""
	if oldest != nil {
		from = oldest.ID
	}
	a.history = append(a.history, fmt.Sprintf("%s before %q: %d", chat, from, count))
	return HistoryResult{Requested: count}, nil
}
func (a *fakeAccount) Relink(context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.relinked++
	return nil
}
func (a *fakeAccount) unlink(context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unlinked = true
	return "", nil
}
func (a *fakeAccount) send(_ context.Context, chat, text string) (*Message, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, chat+": "+text)
	return &Message{Account: a.name, Network: a.network, ChatJID: chat, ID: fmt.Sprintf("SENT%d", len(a.sent)),
		FromMe: true, Timestamp: time.Now(), Kind: "text", Text: text}, nil
}
func (a *fakeAccount) fetchMedia(ctx context.Context, m *Message, f *os.File) error {
	a.fetches.Add(1)
	if a.fetch == nil {
		_, err := f.WriteString("media of " + m.ID)
		return err
	}
	return a.fetch(ctx, m, f)
}

// whatsmeowLikeFetch writes body the way whatsmeow.DownloadToFile does: the encrypted file plus a 10-byte MAC, read
// back from the start to check the MAC, truncated, then decrypted in place. It fails, like whatsmeow, when reading
// back doesn't return what was written. It also refuses a file inside mediaDir, where Docker Desktop's bind mount
// of a Windows folder serves stale reads after a truncate.
func whatsmeowLikeFetch(t *testing.T, mediaDir string, body []byte) func(context.Context, *Message, *os.File) error {
	return func(_ context.Context, _ *Message, f *os.File) error {
		if rel, err := filepath.Rel(mediaDir, f.Name()); err == nil && !strings.HasPrefix(rel, "..") {
			t.Errorf("the download's scratch file %s is inside the media folder", f.Name())
		}
		mac := bytes.Repeat([]byte{0xAA}, 10)
		enc := append(bytes.Map(func(r rune) rune { return r ^ 1 }, body), mac...)
		if _, err := f.Write(enc); err != nil {
			return err
		}
		if err := f.Truncate(int64(len(enc) - len(mac))); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		got, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, enc[:len(enc)-len(mac)]) {
			return whatsmeow.ErrInvalidMediaHMAC
		}
		dec := bytes.Map(func(r rune) rune { return r ^ 1 }, got)
		if _, err := f.WriteAt(dec, 0); err != nil {
			return err
		}
		_, err = f.Seek(0, io.SeekEnd) // whatsmeow leaves the offset anywhere
		return err
	}
}

func TestDownloadWritesTheFileThroughAScratchFile(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	body := []byte("OggS voice note bytes")
	acct := &fakeAccount{name: "447700900111", network: netWhatsApp}
	acct.fetch = whatsmeowLikeFetch(t, c.media.Root(), body)
	c.accounts = []Account{acct}
	m := &Message{Account: acct.name, Network: netWhatsApp, ChatJID: "447700900222@s.whatsapp.net", ID: "VOICE1",
		Timestamp: time.Now(), Kind: "voice", MediaType: "audio", Mimetype: "audio/ogg; codecs=opus"}
	if err := c.store.SaveMessage(ctx, m); err != nil {
		t.Fatal(err)
	}

	// Several callers at once: one fetch, one file, everyone gets its path.
	var wg sync.WaitGroup
	paths := make([]string, 4)
	errs := make([]error, 4)
	for i := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			paths[i], errs[i] = c.download(ctx, "", m.ChatJID, m.ID)
		}()
	}
	wg.Wait()
	for i := range paths {
		if errs[i] != nil || paths[i] != paths[0] {
			t.Fatalf("download %d: %q, %v (first: %q)", i, paths[i], errs[i], paths[0])
		}
	}
	if n := acct.fetches.Load(); n != 1 {
		t.Errorf("fetched %d times, want 1", n)
	}
	if want := "447700900222@s.whatsapp.net/VOICE1.ogg"; paths[0] != want {
		t.Errorf("path %q, want %q", paths[0], want)
	}
	got, err := os.ReadFile(c.media.Path(paths[0]))
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("file holds %q (%v), want %q", got, err, body)
	}
	entries, _ := os.ReadDir(c.media.Path("447700900222@s.whatsapp.net"))
	if len(entries) != 1 {
		t.Errorf("the chat folder holds %d files, want only the voice note (no leftover temp files)", len(entries))
	}
	if stored, _ := c.store.GetMessage(ctx, acct.name, m.ChatJID, m.ID); stored == nil || stored.MediaPath != paths[0] {
		t.Errorf("stored media_path %+v, want %q", stored, paths[0])
	}
}

func TestDownloadFailureLeavesNoFile(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	acct := &fakeAccount{name: "447700900111", network: netWhatsApp,
		fetch: func(_ context.Context, _ *Message, f *os.File) error {
			_, _ = f.WriteString("half a file")
			return describeDownloadError(whatsmeow.ErrMediaDownloadFailedWith410)
		}}
	c.accounts = []Account{acct}
	m := &Message{Account: acct.name, Network: netWhatsApp, ChatJID: "447700900222@s.whatsapp.net", ID: "IMG1",
		Timestamp: time.Now(), Kind: "image", MediaType: "image", Mimetype: "image/jpeg"}
	if err := c.store.SaveMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := c.download(ctx, "", m.ChatJID, m.ID); err == nil || !strings.Contains(err.Error(), "no longer has") {
		t.Fatalf("err = %v, want WhatsApp no longer has the file", err)
	}
	entries, _ := os.ReadDir(c.media.Path("447700900222@s.whatsapp.net"))
	if len(entries) != 0 {
		t.Errorf("the chat folder holds %d files after a failed download, want none", len(entries))
	}
	if stored, _ := c.store.GetMessage(ctx, acct.name, m.ChatJID, m.ID); stored.MediaPath != "" {
		t.Errorf("media_path %q stored for a failed download", stored.MediaPath)
	}
}

func TestDescribeDownloadError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{whatsmeow.ErrMediaDownloadFailedWith403, "no longer has this file"},
		{fmt.Errorf("wrapped: %w", whatsmeow.ErrMediaDownloadFailedWith404), "no longer has this file"},
		{whatsmeow.DownloadHTTPError{Response: &http.Response{StatusCode: 410}}, "no longer has this file"},
		{whatsmeow.ErrInvalidMediaHMAC, "didn't verify"},
		{whatsmeow.ErrInvalidMediaSHA256, "didn't verify"},
		{whatsmeow.ErrInvalidMediaEncSHA256, "didn't verify"},
		{errors.New("connection reset"), "download failed: connection reset"},
	} {
		got := describeDownloadError(tc.err)
		if tc.want == "" {
			if got != nil {
				t.Errorf("%v: got %v, want nil", tc.err, got)
			}
			continue
		}
		if got == nil || !strings.Contains(got.Error(), tc.want) || !errors.Is(got, tc.err) {
			t.Errorf("%v: got %v, want it to say %q and wrap the cause", tc.err, got, tc.want)
		}
	}
}

// Telegram numbers the messages of private chats per account: message 5 with user 100 is a different message in
// each account, with its own file and transcript. A WhatsApp group message seen by two accounts is one message.
func TestMediaAndTranscriptsPerAccount(t *testing.T) {
	forEachDB(t, func(t *testing.T, c *Connector) {
		ctx := context.Background()
		serve := func(body string) func(context.Context, *Message, *os.File) error {
			return func(_ context.Context, _ *Message, f *os.File) error { _, err := f.WriteString(body); return err }
		}
		tgA := &fakeAccount{name: "tg:447700900001", network: netTelegram, fetch: serve("A-PHOTO")}
		tgB := &fakeAccount{name: "tg:447700900002", network: netTelegram, fetch: serve("B-PHOTO")}
		waA := &fakeAccount{name: "447700900001", network: netWhatsApp, fetch: serve("GROUP-PHOTO")}
		waB := &fakeAccount{name: "447700900002", network: netWhatsApp, fetch: serve("GROUP-PHOTO")}
		c.accounts = []Account{tgA, tgB, waA, waB}
		for _, a := range c.accounts {
			chat := "tg:100"
			if a.Network() == netWhatsApp {
				chat = "120363000000000001@g.us"
			}
			if err := c.store.SaveMessage(ctx, &Message{Account: a.Name(), Network: a.Network(), ChatJID: chat, ID: "5",
				Timestamp: time.Now(), Kind: "image", MediaType: "image", Mimetype: "image/jpeg"}); err != nil {
				t.Fatal(err)
			}
		}

		read := func(account, chat string) string {
			t.Helper()
			rel, err := c.download(ctx, account, chat, "5")
			if err != nil {
				t.Fatalf("download for %s: %v", account, err)
			}
			b, _ := os.ReadFile(c.media.Path(rel))
			return string(b)
		}
		if got := read(tgA.name, "tg:100"); got != "A-PHOTO" {
			t.Errorf("account A's photo: %q", got)
		}
		if got := read(tgB.name, "tg:100"); got != "B-PHOTO" {
			t.Errorf("account B's photo: %q, want its own", got)
		}
		if got := read(tgA.name, "tg:100"); got != "A-PHOTO" {
			t.Errorf("account A's photo after B's download: %q", got)
		}
		if read(waA.name, "120363000000000001@g.us") != "GROUP-PHOTO" || read(waB.name, "120363000000000001@g.us") != "GROUP-PHOTO" {
			t.Error("WhatsApp group photo not served to both accounts")
		}
		if n := waA.fetches.Load() + waB.fetches.Load(); n != 1 {
			t.Errorf("the WhatsApp group photo was fetched %d times, want once for both accounts", n)
		}

		// An ID alone, or a Telegram chat without its account, is several messages: an error, never a guess.
		for _, q := range [][2]string{{"", ""}, {"", "tg:100"}} {
			if _, err := c.download(ctx, q[0], q[1], "5"); !errors.Is(err, errAmbiguous) {
				t.Errorf("download(account %q, chat %q, 5): err %v, want errAmbiguous", q[0], q[1], err)
			}
		}
		if m, err := c.store.GetMessage(ctx, "", "120363000000000001@g.us", "5"); err != nil || m.MediaPath == "" {
			t.Errorf("the WhatsApp group message by chat alone: %+v, %v; want a copy with its media", m, err)
		}

		if err := c.store.SetTranscript(ctx, tgA.name, "tg:100", "5", "A's words"); err != nil {
			t.Fatal(err)
		}
		if m, _ := c.store.GetMessage(ctx, tgB.name, "tg:100", "5"); m.Transcript != "" {
			t.Errorf("account B's message got A's transcript %q", m.Transcript)
		}
		if err := c.store.SetTranscript(ctx, waA.name, "120363000000000001@g.us", "5", "group words"); err != nil {
			t.Fatal(err)
		}
		if m, _ := c.store.GetMessage(ctx, waB.name, "120363000000000001@g.us", "5"); m.Transcript != "group words" {
			t.Errorf("the WhatsApp group message's other copy has transcript %q", m.Transcript)
		}
	})
}

// New media in AUTO_DOWNLOAD_CHATS is downloaded in the background; other chats' media waits to be asked for.
func TestAutoDownload(t *testing.T) {
	c := connectorOn(t, newSQLiteStore(t))
	c.autoDownload = set("447700900222@s.whatsapp.net")
	acct := &fakeAccount{name: "447700900111", network: netWhatsApp}
	c.accounts = []Account{acct}
	ctx, cancel := context.WithCancel(context.Background())
	c.startWorkers(ctx)
	defer func() { cancel(); c.waitWorkers() }()

	for _, m := range []*Message{
		{Account: acct.name, Network: netWhatsApp, ChatJID: "447700900222@s.whatsapp.net", ID: "AUTO", Kind: "image", MediaType: "image"},
		{Account: acct.name, Network: netWhatsApp, ChatJID: "447700900333@s.whatsapp.net", ID: "LATER", Kind: "image", MediaType: "image"},
		{Account: acct.name, Network: netWhatsApp, ChatJID: "447700900222@s.whatsapp.net", ID: "TEXT", Kind: "text"},
	} {
		m.Timestamp = time.Now()
		if err := c.store.SaveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		c.afterLive(m)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !c.media.Has("447700900222@s.whatsapp.net/AUTO.jpg") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !c.media.Has("447700900222@s.whatsapp.net/AUTO.jpg") {
		t.Fatal("the auto-download chat's photo wasn't downloaded")
	}
	if n := acct.fetches.Load(); n != 1 {
		t.Errorf("%d downloads, want only the auto-download chat's photo", n)
	}
}
