package main

import (
	"context"
	"testing"
	"time"
)

func TestIsGroupChat(t *testing.T) {
	for chat, want := range map[string]bool{
		"120363000000000000@g.us": true, "447700900222@s.whatsapp.net": false, "1234@lid": false,
		"tg:500": false, "tg:-456": true, "tg:-1000000000789": true,
	} {
		if isGroupChat(chat) != want {
			t.Errorf("isGroupChat(%q) = %v", chat, !want)
		}
	}
}

// Both networks' messages are stored the same way: the message, then its chat (a name only when one is known).
func TestReceivedAndSent(t *testing.T) {
	c := connectorOn(t, newSQLiteStore(t))
	ctx := context.Background()
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	in := &Message{Account: "tg:1", Network: netTelegram, ChatJID: "tg:-456", ID: "9", Timestamp: at, Kind: "text", Text: "hi"}
	if !c.received(ctx, c.logger(), in, "Family", true) {
		t.Fatal("not stored")
	}
	c.sent(ctx, c.logger(), &Message{Account: "tg:1", Network: netTelegram, ChatJID: "tg:-456", ID: "10",
		Timestamp: at.Add(time.Minute), FromMe: true, Kind: "text", Text: "hello"})
	chats, err := c.store.ListChats(ctx, ChatQuery{Account: "tg:1"})
	if err != nil || len(chats) != 1 || chats[0].Name != "Family" || !chats[0].IsGroup || !chats[0].LastMessageAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("chats: %+v, %v", chats, err)
	}
	msgs, _ := c.store.ListMessages(ctx, MessageQuery{Account: "tg:1"})
	if len(msgs) != 2 {
		t.Fatalf("%d messages stored, want 2", len(msgs))
	}
}
