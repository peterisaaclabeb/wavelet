// Package media keeps downloaded photos, videos, voice notes and documents in the media folder: where each
// message's file goes, how it is written there safely, and a check that the folder's storage behaves.
package media

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"wavelet/internal/core"
)

// Dir is the media folder.
type Dir struct {
	root string // as Wavelet sees it (inside the container)
	host string // the same folder as the host sees it, for paths returned to callers ("" = root)
}

// New is the media folder root, which the host sees as host ("" when it is the same).
func New(root, host string) Dir { return Dir{root: root, host: host} }

// Root is the folder as Wavelet sees it.
func (d Dir) Root() string { return d.root }

// Shown is the folder as callers should see it.
func (d Dir) Shown() string {
	if d.host != "" {
		return d.host
	}
	return d.root
}

// Path is a file's full path, as Wavelet sees it, from its path inside the folder (with forward slashes).
func (d Dir) Path(rel string) string { return filepath.Join(d.root, filepath.FromSlash(rel)) }

// HostPath is a file's full path as the host sees it.
func (d Dir) HostPath(rel string) string {
	switch {
	case d.host == "":
		return d.Path(rel)
	case strings.Contains(d.host, `\`): // a Windows host folder
		return strings.TrimRight(d.host, `\`) + `\` + strings.ReplaceAll(rel, "/", `\`)
	}
	return strings.TrimRight(d.host, "/") + "/" + rel
}

// Has tells whether the file is in the folder.
func (d Dir) Has(rel string) bool {
	_, err := os.Stat(d.Path(rel))
	return rel != "" && err == nil
}

// Save writes rel with fetch, which gets an empty scratch file to write (and may read back, seek and truncate).
// The scratch file is in the system temp folder, never in the media folder: WhatsApp's download truncates it and
// reads it back, which a Docker Desktop bind mount of a Windows folder serves stale. The finished file is copied
// in under a temporary name and renamed, so a half-written file never appears and a failure leaves nothing.
func (d Dir) Save(rel string, fetch func(scratch *os.File) error) error {
	full := d.Path(rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	scratch, err := os.CreateTemp("", "wavelet-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(scratch.Name())
	err = fetch(scratch)
	if err == nil {
		err = copyInto(scratch, full)
	}
	if cerr := scratch.Close(); err == nil {
		err = cerr
	}
	return err
}

// copyInto copies src (from its start) to path through a temp file next to it and a rename.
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

// Check writes, truncates, rewrites and reads back a test file in dir, the way downloads use files. An error means
// the storage there serves stale or wrong data (as Docker Desktop's bind mounts of Windows folders have), so
// downloads, or a SQLite database there, may fail or corrupt.
func Check(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".storage-check-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	first := bytes.Repeat([]byte("old "), 16<<10)
	second := bytes.Repeat([]byte("new!"), 4<<10)
	if _, err := f.Write(first); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(second))); err != nil {
		return err
	}
	if _, err := f.WriteAt(second, 0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	got, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, second) {
		return fmt.Errorf("%s gave back %d bytes that differ from the %d just written: its storage serves stale data", dir, len(got), len(second))
	}
	return nil
}

// Key names a message's media: one file per WhatsApp message whichever account saw it (its IDs are unique), one
// per account's copy on Telegram (whose message IDs repeat across accounts).
func Key(m *core.Message) string {
	if m.Network == core.WhatsApp {
		return m.ChatJID + "/" + m.ID
	}
	return m.Account + "/" + m.ChatJID + "/" + m.ID
}

// RelPath is where a message's media goes inside the folder: <chat>/<id>.<ext> for WhatsApp,
// <account>/<chat>/<id>.<ext> for Telegram (see Key).
func RelPath(m *core.Message) string {
	name := safe(m.ID) + ext(m.Mimetype, m.FileName, m.MediaType)
	if m.Network == core.WhatsApp {
		return safe(m.ChatJID) + "/" + name
	}
	return safe(m.Account) + "/" + safe(m.ChatJID) + "/" + name
}

// safe makes a name usable as a file name on every system.
func safe(s string) string {
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, s)
}

// ext is a file's extension: from its name, else its MIME type, else its kind of media.
func ext(mimetype, fileName, mediaType string) string {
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
