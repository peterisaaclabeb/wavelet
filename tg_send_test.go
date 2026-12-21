package main

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// fakeTGRPC records what was sent, and serves a message again (with a fresh file reference) when asked.
type fakeTGRPC struct {
	sent    []*tg.MessagesSendMessageRequest
	refetch *tg.Message
}

func (f *fakeTGRPC) MessagesSendMessage(ctx context.Context, req *tg.MessagesSendMessageRequest) (tg.UpdatesClass, error) {
	f.sent = append(f.sent, req)
	if _, ok := req.Peer.(*tg.InputPeerChannel); ok { // channels answer with full updates
		return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 900, RandomID: req.RandomID}}}, nil
	}
	return &tg.UpdateShortSentMessage{ID: 77, Date: 1_766_000_000}, nil
}

func (f *fakeTGRPC) MessagesGetMessages(ctx context.Context, id []tg.InputMessageClass) (tg.MessagesMessagesClass, error) {
	return &tg.MessagesMessages{Messages: []tg.MessageClass{f.refetch}}, nil
}

func (f *fakeTGRPC) ChannelsGetMessages(ctx context.Context, req *tg.ChannelsGetMessagesRequest) (tg.MessagesMessagesClass, error) {
	return nil, errors.New("not used")
}

func TestTelegramNormalizeChat(t *testing.T) {
	for in, want := range map[string]string{"tg:123": "tg:123", "TG: -1000000000789": "tg:-1000000000789", " tg:-456 ": "tg:-456"} {
		if net, chat, err := normalizeChat(in); err != nil || net != netTelegram || chat != want {
			t.Errorf("%q: %s %s %v", in, net, chat, err)
		}
	}
	for _, bad := range []string{"tg:abc", "tg:", "tg:12-3"} {
		if _, _, err := normalizeChat(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if net, _, _ := normalizeChat("447700900123"); net != netWhatsApp {
		t.Error("a phone number went to Telegram")
	}
}

func TestTelegramSend(t *testing.T) {
	c := newTestConnector(t)
	c.sendAllow = set("tg:100, tg:-456, tg:-1000000000789, tg:42")
	a := linkedTG(t, c)
	a.connected.Store(true)
	f := &fakeTGRPC{}
	tgNet(a).api = f
	ctx := context.Background()

	if _, err := c.Send(ctx, "", "tg:200", "hi"); !errors.Is(err, errNotAllowed) {
		t.Fatalf("outside SEND_ALLOW: %v", err)
	}
	if _, err := c.Send(ctx, "", "tg:100", "hi"); !errors.Is(err, errTGUnknownPeer) {
		t.Fatalf("unknown user: %v", err)
	}
	_ = c.store.SetTGAccessHash(ctx, a.Name(), 100, 11)
	m, err := c.Send(ctx, "", "tg:100", "hi Grace")
	if err != nil || m.ID != "77" || !m.FromMe || m.Sender != "tg:42" {
		t.Fatalf("send: %+v %v", m, err)
	}
	if p, ok := f.sent[0].Peer.(*tg.InputPeerUser); !ok || p.UserID != 100 || p.AccessHash != 11 || f.sent[0].Message != "hi Grace" {
		t.Fatalf("request: %+v", f.sent[0])
	}
	if got := tgMsg(t, c, "tg:100", "77"); got == nil || got.Text != "hi Grace" {
		t.Fatalf("stored: %+v", got)
	}

	// A basic group needs no hash; a channel does, and its ID comes from the updates; yourself is "Saved Messages".
	if _, err := c.Send(ctx, "", "tg:-456", "hello all"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.sent[1].Peer.(*tg.InputPeerChat); !ok {
		t.Fatalf("group peer: %T", f.sent[1].Peer)
	}
	_ = c.store.SetTGAccessHash(ctx, a.Name(), tgChannelPeer(789), 55)
	if m, err := c.Send(ctx, a.Name(), "tg:-1000000000789", "hello club"); err != nil || m.ID != "900" {
		t.Fatalf("channel: %+v %v", m, err)
	}
	if _, err := c.Send(ctx, "", "tg:42", "note to self"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.sent[3].Peer.(*tg.InputPeerSelf); !ok {
		t.Fatalf("self peer: %T", f.sent[3].Peer)
	}
	// A WhatsApp account can't send to a Telegram chat.
	if _, err := c.Send(ctx, "new", "tg:100", "x"); err == nil {
		t.Fatal("sent to Telegram from a WhatsApp account")
	}
}

func TestTelegramDownload(t *testing.T) {
	c := newTestConnector(t)
	a := linkedTG(t, c)
	a.connected.Store(true)
	ctx := context.Background()
	photo := func(ref string) *tg.Message {
		return &tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 100}, Date: 1_766_000_000,
			Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: 1, AccessHash: 2, FileReference: []byte(ref),
				Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "m", Size: 10}, &tg.PhotoSizeProgressive{Type: "y", Sizes: []int{5, 500}},
					&tg.PhotoStrippedSize{Type: "i"}}}}}
	}
	if err := a.tgUpdateHandler().Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: photo("old")}}}); err != nil {
		t.Fatal(err)
	}
	f := &fakeTGRPC{refetch: photo("new")}
	tgNet(a).api = f
	var asked []string
	tgNet(a).dl = func(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error {
		l := loc.(*tg.InputPhotoFileLocation)
		asked = append(asked, string(l.FileReference)+"/"+l.ThumbSize)
		if string(l.FileReference) == "old" {
			_, _ = w.Write([]byte("partial"))
			return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
		_, err := w.Write([]byte("JPEG"))
		return err
	}
	path, err := c.Download(ctx, a.Name(), "tg:100", "5")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "JPEG" {
		t.Fatalf("file holds %q", data)
	}
	if len(asked) != 2 || asked[0] != "old/y" || asked[1] != "new/y" {
		t.Fatalf("downloads: %v", asked)
	}
	// The fresh reference is kept for next time.
	if msg, err := tgDecode(tgMsg(t, c, "tg:100", "5").Raw); err != nil || string(msg.Media.(*tg.MessageMediaPhoto).Photo.(*tg.Photo).FileReference) != "new" {
		t.Fatalf("raw not refreshed: %v", err)
	}
	// A text message has nothing to download.
	_ = a.tgUpdateHandler().Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{
		Message: &tg.Message{ID: 6, PeerID: &tg.PeerUser{UserID: 100}, Date: 1, Message: "text"}}}})
	if _, err := c.Download(ctx, a.Name(), "tg:100", "6"); !errors.Is(err, errNoMedia) {
		t.Fatalf("text download: %v", err)
	}
}

// A basic group whose ID starts with 100 is not a channel (it was read as channel 1234 before).
func TestTelegramChatIDs(t *testing.T) {
	for _, tc := range []struct {
		chat string
		peer tg.PeerClass
	}{
		{"tg:42", &tg.PeerUser{UserID: 42}},
		{"tg:-456", &tg.PeerChat{ChatID: 456}},
		{"tg:-1001234", &tg.PeerChat{ChatID: 1001234}},
		{"tg:-999999999999", &tg.PeerChat{ChatID: 999999999999}},
		{"tg:-1001234567890", &tg.PeerChannel{ChannelID: 1234567890}},
		{"tg:-1000000000789", &tg.PeerChannel{ChannelID: 789}},
	} {
		p, err := tgChatPeer(tc.chat)
		if err != nil || p.String() != tc.peer.String() {
			t.Errorf("tgChatPeer(%q) = %v, %v; want %v", tc.chat, p, err, tc.peer)
		}
		if back := tgPeerChat(p); back != tc.chat {
			t.Errorf("%q went round to %q", tc.chat, back)
		}
	}
	if _, err := tgChatPeer("tg:abc"); err == nil {
		t.Error("tg:abc accepted")
	}
}
