package media

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wavelet/internal/core"
)

func TestNames(t *testing.T) {
	for in, want := range map[[3]string]string{
		{"image/jpeg", "", "image"}:                ".jpg",
		{"audio/ogg; codecs=opus", "", "audio"}:    ".ogg",
		{"application/pdf", "Invoice.PDF", "doc"}:  ".PDF",
		{"", "", "sticker"}:                        ".webp",
		{"application/x-unknown-thing", "", "doc"}: "",
	} {
		if got := ext(in[0], in[1], in[2]); got != want {
			t.Errorf("ext%v = %q, want %q", in, got, want)
		}
	}
	if got := safe(`a/b\c:d*e?f"g<h>i|j`); strings.ContainsAny(got, `/\:*?"<>|`) {
		t.Errorf("safe left unsafe characters: %q", got)
	}
	for _, s := range []string{"", ".", ".."} {
		if safe(s) != "_" {
			t.Errorf("safe(%q) = %q", s, safe(s))
		}
	}
	if len(safe(strings.Repeat("a", 500))) > 200 {
		t.Error("safe did not cap the length")
	}

	wa := &core.Message{Account: "447700900111", Network: core.WhatsApp, ChatJID: "123@g.us", ID: "A", MediaType: "image", Mimetype: "image/jpeg"}
	tg := &core.Message{Account: "tg:447700900111", Network: core.Telegram, ChatJID: "tg:-5", ID: "7", MediaType: "audio", Mimetype: "audio/ogg"}
	if RelPath(wa) != "123@g.us/A.jpg" || RelPath(tg) != "tg_447700900111/tg_-5/7.ogg" {
		t.Errorf("RelPath: %q, %q", RelPath(wa), RelPath(tg))
	}
	if Key(wa) != "123@g.us/A" || Key(tg) != "tg:447700900111/tg:-5/7" {
		t.Errorf("Key: %q, %q", Key(wa), Key(tg))
	}
}

func TestHostPath(t *testing.T) {
	if got := New("/data/media", `C:\data\media\`).HostPath("123@g.us/A.jpg"); got != `C:\data\media\123@g.us\A.jpg` {
		t.Errorf("Windows host: %q", got)
	}
	if got := New("/data/media", "/srv/media/").HostPath("123@g.us/A.jpg"); got != "/srv/media/123@g.us/A.jpg" {
		t.Errorf("Unix host: %q", got)
	}
	root := t.TempDir()
	if got := New(root, "").HostPath("c/A.jpg"); got != filepath.Join(root, "c", "A.jpg") {
		t.Errorf("no host folder: %q", got)
	}
	if New(root, "").Shown() != root || New(root, "/srv").Shown() != "/srv" {
		t.Error("Shown")
	}
}

func TestSave(t *testing.T) {
	d := New(t.TempDir(), "")
	err := d.Save("chat/A.jpg", func(f *os.File) error {
		if strings.HasPrefix(f.Name(), d.Root()) {
			t.Errorf("scratch file %s is in the media folder", f.Name())
		}
		f.WriteString("encrypted+MAC")
		f.Truncate(9)
		f.Seek(0, io.SeekStart)
		f.WriteString("plaintext")
		return nil
	})
	if b, _ := os.ReadFile(d.Path("chat/A.jpg")); err != nil || string(b) != "plaintext" || !d.Has("chat/A.jpg") {
		t.Fatalf("saved %q, %v", b, err)
	}
	failed := errors.New("gone")
	if err := d.Save("chat/B.jpg", func(f *os.File) error { f.WriteString("half"); return failed }); !errors.Is(err, failed) {
		t.Fatalf("err %v", err)
	}
	if entries, _ := os.ReadDir(d.Path("chat")); len(entries) != 1 || d.Has("chat/B.jpg") || d.Has("") {
		t.Errorf("after a failed save the folder holds %d files", len(entries))
	}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	if err := Check(dir); err != nil {
		t.Fatalf("a normal folder failed the check: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the check left %d files", len(entries))
	}
	if err := Check(filepath.Join(dir, "new", "folder")); err != nil {
		t.Errorf("a folder that doesn't exist yet: %v", err)
	}
}
