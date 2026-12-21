package main

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
)

func linkedTG(t *testing.T, c *Connector) *tgAccount {
	t.Helper()
	a := c.addTelegram("tg:447700900123")
	a.self.Store(42)
	a.linked.Store(true)
	a.historyPause = 0
	a.net = &fakeTGNet{}
	return a
}

// fakeTGNet stands in for Telegram: api answers calls, dl serves downloads.
type fakeTGNet struct {
	api tgRPC
	dl  func(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error
}

func (f *fakeTGNet) rpc() tgRPC { return f.api }

func (f *fakeTGNet) download(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error {
	if f.dl == nil {
		return errors.New("not connected to Telegram")
	}
	return f.dl(ctx, loc, w)
}

// tgNet is the account's fake Telegram (see linkedTG).
func tgNet(a *tgAccount) *fakeTGNet { return a.net.(*fakeTGNet) }

func tgMsg(t *testing.T, c *Connector, chat, id string) *Message {
	t.Helper()
	m, err := c.store.GetMessage(context.Background(), "tg:447700900123", chat, id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTelegramUpdates(t *testing.T) {
	c := newTestConnector(t)
	a := linkedTG(t, c)
	ctx := context.Background()
	d := a.tgUpdateHandler()
	grace := &tg.User{ID: 100, FirstName: "Grace", LastName: "Hopper", AccessHash: 1}
	handle := func(us ...tg.UpdateClass) {
		t.Helper()
		err := d.Handle(ctx, &tg.Updates{Updates: us, Users: []tg.UserClass{grace},
			Chats: []tg.ChatClass{
				&tg.Chat{ID: 456, Title: "Family"},
				&tg.Channel{ID: 789, Title: "Book club", Megagroup: true},
				&tg.Channel{ID: 555, Title: "News", Broadcast: true},
			}})
		if err != nil {
			t.Fatal(err)
		}
	}
	const date = 1_766_000_000

	// A private chat: incoming (no from_id) and outgoing.
	handle(
		&tg.UpdateNewMessage{Message: &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 100}, Date: date, Message: "hi"}},
		&tg.UpdateNewMessage{Message: &tg.Message{ID: 2, Out: true, PeerID: &tg.PeerUser{UserID: 100}, Date: date + 1, Message: "hello"}},
	)
	if m := tgMsg(t, c, "tg:100", "1"); m == nil || m.Sender != "tg:100" || m.SenderName != "Grace Hopper" || m.FromMe ||
		m.Text != "hi" || m.Network != netTelegram || m.Timestamp.Unix() != date || len(m.Raw) == 0 {
		t.Fatalf("incoming: %+v", m)
	}
	if m := tgMsg(t, c, "tg:100", "2"); m == nil || m.Sender != "tg:42" || !m.FromMe {
		t.Fatalf("outgoing: %+v", m)
	}
	if name := c.store.ChatName(ctx, a.Name(), "tg:100"); name != "Grace Hopper" {
		t.Fatalf("chat name %q", name)
	}

	// A basic group: a photo in an album, replying to another message.
	handle(&tg.UpdateNewMessage{Message: &tg.Message{ID: 3, PeerID: &tg.PeerChat{ChatID: 456}, FromID: &tg.PeerUser{UserID: 100},
		Date: date, Message: "the view", Media: &tg.MessageMediaPhoto{}, GroupedID: 9, ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 1}}})
	if m := tgMsg(t, c, "tg:-456", "3"); m == nil || m.Kind != "image" || m.Text != "the view" || m.AlbumParent != "9" ||
		m.QuotedID != "1" || m.Sender != "tg:100" {
		t.Fatalf("group photo: %+v", m)
	}

	// A supergroup: a voice message, and a sticker (which also carries video attributes).
	handle(
		&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 789}, FromID: &tg.PeerUser{UserID: 100},
			Date: date, Media: &tg.MessageMediaDocument{Document: &tg.Document{MimeType: "audio/ogg", Size: 1234,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true}, &tg.DocumentAttributeFilename{FileName: "v.ogg"}}}}}},
		&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 2, PeerID: &tg.PeerChannel{ChannelID: 789}, FromID: &tg.PeerUser{UserID: 100},
			Date: date, Media: &tg.MessageMediaDocument{Document: &tg.Document{MimeType: "video/webm",
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeSticker{}, &tg.DocumentAttributeVideo{}}}}}},
	)
	if m := tgMsg(t, c, "tg:-1000000000789", "1"); m == nil || m.Kind != "voice" || m.MediaType != "audio" || m.FileName != "v.ogg" || m.FileLength != 1234 ||
		m.Mimetype != "audio/ogg" {
		t.Fatalf("voice: %+v", m)
	}
	if m := tgMsg(t, c, "tg:-1000000000789", "2"); m == nil || m.Kind != "sticker" {
		t.Fatalf("sticker: %+v", m)
	}

	// Broadcast channels are left out unless TELEGRAM_CHANNELS is on; service messages are never kept.
	post := &tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 1, Post: true, PeerID: &tg.PeerChannel{ChannelID: 555},
		Date: date, Message: "headline", PostAuthor: "Editor"}}
	handle(post, &tg.UpdateNewMessage{Message: &tg.MessageService{ID: 4, PeerID: &tg.PeerChat{ChatID: 456}, Date: date,
		Action: &tg.MessageActionChatAddUser{Users: []int64{100}}}})
	if tgMsg(t, c, "tg:-1000000000555", "1") != nil || tgMsg(t, c, "tg:-456", "4") != nil {
		t.Fatal("kept a channel post or a service message")
	}
	c.tgChannels = true
	handle(post)
	if m := tgMsg(t, c, "tg:-1000000000555", "1"); m == nil || m.Sender != "tg:-1000000000555" || m.SenderName != "Editor" {
		t.Fatalf("channel post: %+v", m)
	}

	// Edits: a reaction (same text) isn't an edit; a new text is.
	handle(&tg.UpdateEditMessage{Message: &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 100}, Date: date, Message: "hi"}})
	if m := tgMsg(t, c, "tg:100", "1"); m.Edited {
		t.Fatal("a reaction marked the message edited")
	}
	handle(&tg.UpdateEditMessage{Message: &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 100}, Date: date, Message: "hi there"}},
		&tg.UpdateEditChannelMessage{Message: &tg.Message{ID: 9, PeerID: &tg.PeerChannel{ChannelID: 789}, Date: date, Message: "new to us"}})
	if m := tgMsg(t, c, "tg:100", "1"); !m.Edited || m.Text != "hi there" {
		t.Fatalf("edit: %+v", m)
	}
	if m := tgMsg(t, c, "tg:-1000000000789", "9"); m == nil || m.Text != "new to us" {
		t.Fatalf("edit of an unseen message: %+v", m)
	}

	// Deletes: by ID alone in private chats and basic groups (not touching the supergroup's message 1), and by chat
	// in supergroups.
	handle(&tg.UpdateDeleteMessages{Messages: []int{1, 3}})
	if !tgMsg(t, c, "tg:100", "1").Deleted || !tgMsg(t, c, "tg:-456", "3").Deleted || tgMsg(t, c, "tg:-1000000000789", "1").Deleted ||
		tgMsg(t, c, "tg:100", "2").Deleted {
		t.Fatal("private delete went wrong")
	}
	handle(&tg.UpdateDeleteChannelMessages{ChannelID: 789, Messages: []int{2}})
	if !tgMsg(t, c, "tg:-1000000000789", "2").Deleted || tgMsg(t, c, "tg:-1000000000789", "1").Deleted {
		t.Fatal("channel delete went wrong")
	}

	// Nothing is stored while the account isn't logged in.
	a.linked.Store(false)
	handle(&tg.UpdateNewMessage{Message: &tg.Message{ID: 50, PeerID: &tg.PeerUser{UserID: 100}, Date: date, Message: "early"}})
	if tgMsg(t, c, "tg:100", "50") != nil {
		t.Fatal("saved a message before login")
	}
}

func TestTelegramStateStorage(t *testing.T) {
	c := newTestConnector(t)
	a := linkedTG(t, c)
	ctx := context.Background()
	s := tgStateStorage{a}
	if _, ok, err := s.GetState(ctx, 42); ok || err != nil {
		t.Fatalf("state before any: %v %v", ok, err)
	}
	if err := s.SetState(ctx, 42, updates.State{Pts: 1, Qts: 2, Date: 3, Seq: 4}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []func() error{
		func() error { return s.SetPts(ctx, 42, 10) },
		func() error { return s.SetQts(ctx, 42, 20) },
		func() error { return s.SetDateSeq(ctx, 42, 30, 40) },
		func() error { return s.SetChannelPts(ctx, 42, 789, 7) },
		func() error { return s.SetChannelAccessHash(ctx, 42, 789, -5) },
		func() error { return s.SetUserAccessHash(ctx, 42, 100, 6) },
	} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	if st, ok, _ := s.GetState(ctx, 42); !ok || st != (updates.State{Pts: 10, Qts: 20, Date: 30, Seq: 40}) {
		t.Fatalf("state %+v", st)
	}
	if pts, ok, _ := s.GetChannelPts(ctx, 42, 789); !ok || pts != 7 {
		t.Fatalf("channel pts %d", pts)
	}
	n := 0
	_ = s.ForEachChannels(ctx, 42, func(_ context.Context, ch int64, pts int) error {
		if ch == 789 && pts == 7 {
			n++
		}
		return nil
	})
	if n != 1 {
		t.Fatal("ForEachChannels missed the channel")
	}
	// Channels' hashes are kept under their Bot API ID (-1000000000789), users' under their own.
	if h, ok, _ := c.store.TGAccessHash(ctx, a.Name(), -1000000000789); !ok || h != -5 {
		t.Fatalf("channel hash %d %v", h, ok)
	}
	if h, ok, _ := s.GetUserAccessHash(ctx, 42, 100); !ok || h != 6 {
		t.Fatalf("user hash %d", h)
	}
	if h, ok, _ := s.GetChannelAccessHash(ctx, 42, 789); !ok || h != -5 {
		t.Fatalf("channel hash back %d", h)
	}
}
