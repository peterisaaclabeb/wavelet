package main

import (
	"context"
	"fmt"
)

// Reading single chats and messages, a chat's media and its whole history, and asking for older messages: what the
// API's /api/chats/{chat}… and /api/messages/{chat}/{id}… routes do. A chat ID may be written as people write it
// (+44 7700 900123, tg:123); account narrows it down ("" = any, when only one account has the chat).

// findChat reads a chat ID as people write it and finds the chat.
func (c *Connector) findChat(ctx context.Context, account, chat string) (*Chat, error) {
	_, jid, err := normalizeChat(chat)
	if err != nil {
		return nil, err
	}
	ch, err := c.store.GetChat(ctx, accountName(account), jid)
	if err != nil {
		return nil, err
	}
	if ch == nil {
		return nil, mark(fmt.Errorf("chat %s not found", jid), errNotFound)
	}
	return ch, nil
}

// Chat is one chat.
func (c *Connector) Chat(ctx context.Context, account, chat string) (*Chat, error) {
	return c.findChat(ctx, account, chat)
}

// Message is one message (see Store.GetMessage).
func (c *Connector) Message(ctx context.Context, account, chat, id string) (*Message, error) {
	if chat != "" {
		if _, jid, err := normalizeChat(chat); err == nil {
			chat = jid
		}
	}
	m, err := c.store.GetMessage(ctx, accountName(account), chat, id)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, mark(fmt.Errorf("message %s not found", id), errNotFound)
	}
	return m, nil
}

// MediaFile downloads a message's media if it isn't yet, and returns the file's path as Wavelet sees it.
func (c *Connector) MediaFile(ctx context.Context, account, chat, id string) (string, *Message, error) {
	m, err := c.Message(ctx, account, chat, id)
	if err != nil {
		return "", nil, err
	}
	rel, err := c.download(ctx, m.Account, m.ChatJID, m.ID)
	if err != nil {
		return "", nil, err
	}
	return c.media.Path(rel), m, nil
}

// ExportChat calls fn with the chat, then with each of its stored messages, oldest first.
func (c *Connector) ExportChat(ctx context.Context, account, chat string, start func(*Chat) error, fn func(Message) error) error {
	ch, err := c.findChat(ctx, account, chat)
	if err != nil {
		return err
	}
	if err := start(ch); err != nil {
		return err
	}
	return c.store.EachMessage(ctx, ch.Account, ch.JID, fn)
}

// maxHistoryRequest is the most older messages one request may ask for.
const maxHistoryRequest = 1000

// FetchOlder gets up to count messages of a chat older than the oldest one stored (default 50).
func (c *Connector) FetchOlder(ctx context.Context, account, chat string, count int) (HistoryResult, error) {
	if count <= 0 {
		count = 50
	}
	count = min(count, maxHistoryRequest)
	ch, err := c.findChat(ctx, account, chat)
	if err != nil {
		return HistoryResult{}, err
	}
	a, err := c.Account(ch.Account)
	if err != nil {
		return HistoryResult{}, err
	}
	if !a.Connected() {
		return HistoryResult{}, mark(fmt.Errorf("account %s is not connected", a.Name()), errNotConnected)
	}
	oldest, err := c.store.OldestMessage(ctx, ch.Account, ch.JID)
	if err != nil {
		return HistoryResult{}, err
	}
	res, err := a.fetchOlder(ctx, ch.JID, oldest, count)
	res.Account, res.Chat = ch.Account, ch.JID
	return res, err
}
