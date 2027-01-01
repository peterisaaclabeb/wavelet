package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Settings changed over the API are kept in the database: after a restart they still replace wavelet.env's, until
// they are reset.
func TestSettingsChangedOverTheAPI(t *testing.T) {
	st := newSQLiteStore(t)
	ctx := context.Background()
	start := func() *Connector {
		c := connectorOn(t, st) // wavelet.env: AUTO_DOWNLOAD_CHATS=tg:500
		c.autoDownload = set("tg:500")
		if err := c.loadSettings(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := start()
	on, list := true, []string{"+44 7700 900333"}
	s, err := c.ChangeSettings(ctx, SettingsChange{ReadOnly: &on, AutoDownloadChats: &list})
	if err != nil || !s.ReadOnly || strings.Join(s.AutoDownloadChats, ",") != "447700900333@s.whatsapp.net" ||
		strings.Join(s.Changed, ",") != "auto_download_chats,read_only" {
		t.Fatalf("changed: %+v, %v", s, err)
	}
	if c = start(); !c.isReadOnly() || !c.autoDownloads("447700900333@s.whatsapp.net") || c.autoDownloads("tg:500") {
		t.Fatal("the change was lost in the restart")
	}
	empty := []string{}
	if s, err := c.ChangeSettings(ctx, SettingsChange{AutoDownloadChats: &empty}); err != nil || len(s.AutoDownloadChats) != 0 || !s.ReadOnly {
		t.Fatalf("emptied: %+v, %v", s, err)
	}
	if c = start(); len(c.Settings().AutoDownloadChats) != 0 {
		t.Fatal("an emptied list came back after a restart")
	}

	s, err = c.ResetSettings(ctx)
	if err != nil || s.ReadOnly || strings.Join(s.AutoDownloadChats, ",") != "tg:500" || len(s.Changed) != 0 {
		t.Fatalf("reset: %+v, %v", s, err)
	}
	if c = start(); c.isReadOnly() || !c.autoDownloads("tg:500") {
		t.Fatal("the reset was lost in the restart")
	}
}

// An install whose database still has the old list of chats to send to starts read-only, until the owner chooses.
func TestUpgradeFromSendAllow(t *testing.T) {
	st := newSQLiteStore(t)
	ctx := context.Background()
	start := func(unset bool) *Connector {
		c := connectorOn(t, st)
		c.readOnlyUnset = unset
		if err := c.loadSettings(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if start(true).isReadOnly() {
		t.Fatal("a new install is read-only")
	}
	if err := st.SetState(ctx, oldSendAllowKey, "list:tg:500"); err != nil {
		t.Fatal(err)
	}
	if !start(true).isReadOnly() {
		t.Fatal("the upgrade opened sending to every chat")
	}
	if start(false).isReadOnly() {
		t.Fatal("READ_ONLY=false in wavelet.env was ignored")
	}
	off := false
	if s, err := start(true).ChangeSettings(ctx, SettingsChange{ReadOnly: &off}); err != nil || s.ReadOnly {
		t.Fatalf("turning sending on: %+v, %v", s, err)
	}
	c := start(true)
	if c.isReadOnly() {
		t.Fatal("the choice was lost in the restart")
	}
	if s, err := c.ResetSettings(ctx); err != nil || !s.ReadOnly {
		t.Fatalf("a reset opened sending to every chat: %+v, %v", s, err)
	}
}

func TestTextLine(t *testing.T) {
	at := time.Date(2026, 12, 21, 9, 5, 0, 0, time.Local)
	for _, tc := range []struct {
		m    Message
		want string
	}{
		{Message{Timestamp: at, SenderName: "Nesreen", Text: "hi\nthere"}, "[2026-12-21 09:05] Nesreen: hi\n    there"},
		{Message{Timestamp: at, FromMe: true, Kind: "image", MediaType: "image", Text: "look"}, "[2026-12-21 09:05] me: <image> look"},
		{Message{Timestamp: at, Sender: "tg:5", Kind: "voice", MediaType: "audio", Transcript: "call me"}, "[2026-12-21 09:05] tg:5: <voice> [transcript: call me]"},
		{Message{Timestamp: at, Sender: "x", Kind: "document", MediaType: "document", FileName: "a.pdf", Deleted: true}, "[2026-12-21 09:05] x: <document a.pdf> (deleted)"},
	} {
		if got := textLine(tc.m); got != tc.want {
			t.Errorf("textLine = %q, want %q", got, tc.want)
		}
	}
}
