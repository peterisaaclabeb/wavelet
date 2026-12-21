package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// SEND_ALLOW changed over the API is kept in the database: after a restart it still replaces wavelet.env's, until
// it is reset.
func TestSettingsChangedOverTheAPI(t *testing.T) {
	st := newSQLiteStore(t)
	ctx := context.Background()
	start := func() *Connector {
		c := connectorOn(t, st) // wavelet.env: SEND_ALLOW=447700900222@s.whatsapp.net,tg:500
		if err := c.loadSettings(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := start()
	list := []string{"+44 7700 900333"}
	s, err := c.ChangeSettings(ctx, SettingsChange{SendAllow: &list})
	if err != nil || strings.Join(s.SendAllow, ",") != "447700900333@s.whatsapp.net" || strings.Join(s.Changed, ",") != "send_allow" {
		t.Fatalf("changed: %+v, %v", s, err)
	}
	if !c.mayMessage("447700900333@s.whatsapp.net") || c.mayMessage("tg:500") {
		t.Fatal("the new list isn't the one used")
	}

	c = start() // a restart
	if !c.mayMessage("447700900333@s.whatsapp.net") || c.mayMessage("tg:500") {
		t.Fatal("the change was lost in the restart")
	}
	empty := []string{}
	if s, err := c.ChangeSettings(ctx, SettingsChange{AutoDownloadChats: &empty}); err != nil || len(s.AutoDownloadChats) != 0 {
		t.Fatalf("emptied: %+v, %v", s, err)
	}
	if c = start(); len(c.Settings().AutoDownloadChats) != 0 {
		t.Fatal("an emptied list came back after a restart")
	}

	s, err = c.ResetSettings(ctx)
	if err != nil || strings.Join(s.SendAllow, ",") != "447700900222@s.whatsapp.net,tg:500" || len(s.Changed) != 0 {
		t.Fatalf("reset: %+v, %v", s, err)
	}
	if c = start(); !c.mayMessage("tg:500") {
		t.Fatal("the reset was lost in the restart")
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
