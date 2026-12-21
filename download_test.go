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
}

func (a *fakeAccount) Name() string    { return a.name }
func (a *fakeAccount) Network() string { return a.network }
func (a *fakeAccount) Linked() bool    { return true }
func (a *fakeAccount) Connected() bool { return true }
func (a *fakeAccount) Status() AccountStatus {
	return AccountStatus{Account: a.name, Network: a.network, Linked: true, Connected: true}
}
func (a *fakeAccount) stop() {}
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
	acct.fetch = whatsmeowLikeFetch(t, c.mediaDir, body)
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
	got, err := os.ReadFile(filepath.Join(c.mediaDir, paths[0]))
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("file holds %q (%v), want %q", got, err, body)
	}
	entries, _ := os.ReadDir(filepath.Join(c.mediaDir, "447700900222@s.whatsapp.net"))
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
	entries, _ := os.ReadDir(filepath.Join(c.mediaDir, "447700900222@s.whatsapp.net"))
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
