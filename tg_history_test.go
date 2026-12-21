package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// fakeHistory serves a chat list and each chat's messages, and refuses the first request with FLOOD_WAIT.
type fakeHistory struct {
	flooded  bool
	dialogs  int
	requests []*tg.MessagesGetHistoryRequest
}

func (f *fakeHistory) MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error) {
	f.dialogs++
	if !f.flooded {
		f.flooded = true
		return nil, tgerr.New(420, "FLOOD_WAIT_0")
	}
	if req.FolderID == 1 { // the archive: one chat, also listed in the main list (seen once)
		return &tg.MessagesDialogs{Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChat{ChatID: 456}, TopMessage: 5}},
			Chats: []tg.ChatClass{&tg.Chat{ID: 456, Title: "Family"}}}, nil
	}
	return &tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 100}, TopMessage: 250},
			&tg.Dialog{Peer: &tg.PeerChat{ChatID: 456}, TopMessage: 5},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 555}, TopMessage: 9},
			&tg.DialogFolder{},
		},
		Messages: []tg.MessageClass{&tg.Message{ID: 250, PeerID: &tg.PeerUser{UserID: 100}, Date: 1_766_000_000, Message: "latest"}},
		Users:    []tg.UserClass{&tg.User{ID: 100, FirstName: "Grace", AccessHash: 11}},
		Chats: []tg.ChatClass{&tg.Chat{ID: 456, Title: "Family"},
			&tg.Channel{ID: 555, Title: "News", Broadcast: true, AccessHash: 55}},
	}, nil
}

// MessagesGetHistory: chat tg:100 has messages 1..250, tg:-456 has 1..5.
func (f *fakeHistory) MessagesGetHistory(ctx context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
	f.requests = append(f.requests, req)
	top, peer := 0, tg.PeerClass(nil)
	switch p := req.Peer.(type) {
	case *tg.InputPeerUser:
		if p.AccessHash != 11 {
			return nil, tgerr.New(400, "PEER_ID_INVALID")
		}
		top, peer = 250, &tg.PeerUser{UserID: 100}
	case *tg.InputPeerChat:
		top, peer = 5, &tg.PeerChat{ChatID: 456}
	default:
		return nil, tgerr.New(400, "CHANNEL_PRIVATE")
	}
	start := top
	if req.OffsetID != 0 {
		start = req.OffsetID - 1
	}
	var msgs []tg.MessageClass
	for id := start; id >= 1 && len(msgs) < req.Limit; id-- {
		msgs = append(msgs, &tg.Message{ID: id, PeerID: peer, FromID: &tg.PeerUser{UserID: 100}, Date: 1_765_000_000 + id, Message: "m"})
	}
	return &tg.MessagesMessagesSlice{Count: top, Messages: msgs, Users: []tg.UserClass{&tg.User{ID: 100, FirstName: "Grace"}}}, nil
}

func TestTelegramHistory(t *testing.T) {
	c := newTestConnector(t)
	c.tgHistory = 120
	a := linkedTG(t, c)
	ctx := context.Background()
	f := &fakeHistory{}
	a.fetchHistory(ctx, f)

	// 120 of tg:100's 250 messages (two requests: 100, then 20 older ones), all 5 of the group's.
	msgs, err := c.store.ListMessages(ctx, MessageQuery{Account: a.Name(), Chat: "tg:100", Limit: 1000})
	if err != nil || len(msgs) != 120 {
		t.Fatalf("tg:100 has %d messages (%v)", len(msgs), err)
	}
	if m := tgMsg(t, c, "tg:100", "131"); m == nil || m.SenderName != "Grace" {
		t.Fatalf("oldest fetched: %+v", m)
	}
	if tgMsg(t, c, "tg:100", "130") != nil {
		t.Fatal("fetched more than TELEGRAM_HISTORY")
	}
	if msgs, _ := c.store.ListMessages(ctx, MessageQuery{Account: a.Name(), Chat: "tg:-456", Limit: 100}); len(msgs) != 5 {
		t.Fatalf("group has %d messages", len(msgs))
	}
	// The broadcast channel is left out; chats get their names; nothing more is asked for than needed.
	if len(f.requests) != 3 || f.requests[1].OffsetID != 151 || f.requests[1].Limit != 20 {
		t.Fatalf("requests: %d", len(f.requests))
	}
	if c.store.ChatName(ctx, a.Name(), "tg:-456") != "Family" || c.store.ChatName(ctx, a.Name(), "tg:100") != "Grace" {
		t.Fatal("chat names missing")
	}
	if a.Status().History != "" {
		t.Fatalf("status after: %q", a.Status().History)
	}

	// It runs once: a reconnect doesn't fetch again.
	a.fetchHistory(ctx, f)
	if len(f.requests) != 3 {
		t.Fatal("fetched the history twice")
	}
	// Unlinking forgets that it ran, so linking again fetches again.
	if err := c.store.DeleteTGAccount(ctx, a.Name()); err != nil {
		t.Fatal(err)
	}
	if state(t, c, tgHistoryKey(a.Name())) != "" {
		t.Fatal("history flag kept after unlinking")
	}

	// TELEGRAM_HISTORY=0 fetches no messages (the chat list is still refreshed); TELEGRAM_CHANNELS=true includes the
	// channel (which then fails, and is skipped).
	c.tgHistory = 0
	g := &fakeHistory{flooded: true}
	a.fetchHistory(ctx, g)
	if len(g.requests) != 0 {
		t.Fatal("TELEGRAM_HISTORY=0 still fetched messages")
	}
	_ = c.store.DeleteTGAccount(ctx, a.Name())
	c.tgHistory, c.tgChannels = 5, true
	h := &fakeHistory{flooded: true}
	a.fetchHistory(ctx, h)
	if len(h.requests) != 3 || state(t, c, tgHistoryKey(a.Name())) != "done" {
		t.Fatalf("with channels: %d requests", len(h.requests))
	}
}

// fakeNames serves a chat list of users with and without names; MessagesGetHistory isn't expected.
type fakeNames struct{ users []tg.UserClass }

func (f *fakeNames) MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error) {
	if req.FolderID == 1 {
		return &tg.MessagesDialogs{}, nil
	}
	var dialogs []tg.DialogClass
	for _, u := range f.users {
		dialogs = append(dialogs, &tg.Dialog{Peer: &tg.PeerUser{UserID: u.(*tg.User).ID}})
	}
	return &tg.MessagesDialogs{Dialogs: dialogs, Users: f.users}, nil
}

func (f *fakeNames) MessagesGetHistory(ctx context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
	return nil, tgerr.New(400, "UNEXPECTED")
}

func TestTelegramChatNames(t *testing.T) {
	c := newTestConnector(t)
	c.tgHistory = 0
	a := linkedTG(t, c)
	ctx := context.Background()
	f := &fakeNames{users: []tg.UserClass{
		&tg.User{ID: 1, Deleted: true, AccessHash: 1},
		&tg.User{ID: 2, Username: "ada", AccessHash: 2},
		&tg.User{ID: 3, Phone: "447700900123", AccessHash: 3},
		&tg.User{ID: 4, AccessHash: 4},
		&tg.User{ID: 5, FirstName: "Old", AccessHash: 5},
	}}
	a.fetchHistory(ctx, f)
	want := map[string]string{"tg:1": "Deleted Account", "tg:2": "ada", "tg:3": "+447700900123", "tg:4": "", "tg:5": "Old"}
	for chat, name := range want {
		if got := c.store.ChatName(ctx, a.Name(), chat); got != name {
			t.Errorf("%s is named %q, want %q", chat, got, name)
		}
	}

	// Every login refreshes the names, even after the history has been fetched.
	f.users[4] = &tg.User{ID: 5, FirstName: "New", LastName: "Name", AccessHash: 5}
	a.fetchHistory(ctx, f)
	if got := c.store.ChatName(ctx, a.Name(), "tg:5"); got != "New Name" {
		t.Fatalf("renamed chat is %q", got)
	}
}

// A history fetch that stopped halfway carries on with the chats not fetched yet.
func TestTelegramHistoryResume(t *testing.T) {
	c := newTestConnector(t)
	c.tgHistory = 120
	a := linkedTG(t, c)
	ctx := context.Background()
	if err := c.store.SetState(ctx, tgHistoryKey(a.Name()), "partial:tg:100"); err != nil {
		t.Fatal(err)
	}
	f := &fakeHistory{flooded: true}
	a.fetchHistory(ctx, f)
	if len(f.requests) != 1 {
		t.Fatalf("%d history requests, want 1 (only the group)", len(f.requests))
	}
	if _, ok := f.requests[0].Peer.(*tg.InputPeerChat); !ok {
		t.Fatalf("fetched %T again", f.requests[0].Peer)
	}
	if got := state(t, c, tgHistoryKey(a.Name())); got != "done" {
		t.Fatalf("state %q", got)
	}
}

// Messages in Saved Messages (the chat with yourself) are yours, even forwarded ones without Out set; chats with
// no stored messages (only "joined Telegram" and the like) aren't listed.
func TestTelegramSavedMessagesAndEmptyChats(t *testing.T) {
	c := newTestConnector(t)
	a := linkedTG(t, c) // self is 42
	ctx := context.Background()
	m, ok := a.tgMessage(tg.Entities{}, &tg.Message{ID: 7, PeerID: &tg.PeerUser{UserID: 42}, Message: "note",
		FwdFrom: tg.MessageFwdHeader{Date: 1}})
	if !ok || !m.FromMe || m.Sender != "tg:42" {
		t.Fatalf("saved message: %+v", m)
	}
	if m, _ := a.tgMessage(tg.Entities{}, &tg.Message{ID: 8, PeerID: &tg.PeerUser{UserID: 7}, Message: "hi"}); m.FromMe {
		t.Fatal("someone else's message is from me")
	}

	if err := c.store.UpsertChat(ctx, a.Name(), "tg:7", "Joined only", false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	list := func() int {
		chats, err := c.store.ListChats(ctx, ChatQuery{Network: netTelegram})
		if err != nil {
			t.Fatal(err)
		}
		return len(chats)
	}
	if n := list(); n != 0 {
		t.Fatalf("%d chats listed before any message", n)
	}
	if err := c.store.SaveMessage(ctx, &Message{Account: a.Name(), ChatJID: "tg:7", ID: "1", Kind: "text", Text: "hi",
		Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if n := list(); n != 1 {
		t.Fatalf("%d chats listed after a message", n)
	}
}

// Older messages of one chat on request: from the oldest one stored, back.
func TestTelegramFetchOlder(t *testing.T) {
	c := newTestConnector(t)
	c.tgHistory = 100
	a := linkedTG(t, c)
	a.connected.Store(true)
	ctx := context.Background()
	f := &fakeHistory{}
	a.fetchHistory(ctx, f) // tg:100's latest 100: 151..250
	tgNet(a).api = struct {
		*fakeTGRPC
		*fakeHistory
	}{&fakeTGRPC{}, f}

	f.requests = nil
	res, err := c.FetchOlder(ctx, "", "tg:100", 30)
	if err != nil || res.Fetched != 30 || res.Account != a.Name() || res.Chat != "tg:100" {
		t.Fatalf("FetchOlder: %+v, %v", res, err)
	}
	if len(f.requests) != 1 || f.requests[0].OffsetID != 151 {
		t.Fatalf("asked for %+v, want messages before 151", f.requests)
	}
	if m, _ := c.store.OldestMessage(ctx, a.Name(), "tg:100"); m == nil || m.ID != "121" {
		t.Fatalf("oldest stored is now %+v, want 121", m)
	}
	// The start of the chat: fewer than asked for.
	if res, err := c.FetchOlder(ctx, "", "tg:100", 500); err != nil || res.Fetched != 120 {
		t.Fatalf("to the start: %+v, %v", res, err)
	}
	if _, err := c.FetchOlder(ctx, "", "tg:999", 10); !errors.Is(err, errNotFound) {
		t.Fatalf("unknown chat: %v", err)
	}
	a.connected.Store(false)
	if _, err := c.FetchOlder(ctx, "", "tg:100", 10); !errors.Is(err, errNotConnected) {
		t.Fatalf("not connected: %v", err)
	}
}
