package main

import (
	"context"
	"strings"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// Every account hands what it receives and sends to the connector, which stores it the same way for both networks:
// the message, then its chat (name, group or not, latest message time), then for a live message the log line and
// the background work (auto-download, transcription).

// isGroupChat tells a group (or channel) chat from a one-to-one chat by its ID.
func isGroupChat(chat string) bool {
	return strings.HasSuffix(chat, "@g.us") || strings.HasPrefix(chat, "tg:-")
}

// received stores a message an account received. chatName is "" when unknown (a stored name is kept). History
// isn't live: it is stored quietly. It reports whether the message was stored.
func (c *Connector) received(ctx context.Context, log waLog.Logger, m *Message, chatName string, live bool) bool {
	if err := c.store.SaveMessage(ctx, m); err != nil {
		log.Errorf("Saving message %s in %s failed: %v", m.ID, m.ChatJID, err)
		return false
	}
	if err := c.store.UpsertChat(ctx, m.Account, m.ChatJID, chatName, isGroupChat(m.ChatJID), m.Timestamp); err != nil {
		log.Warnf("Saving chat %s failed: %v", m.ChatJID, err)
	}
	if live {
		log.Infof("%s %s in %s", m.Timestamp.Local().Format("15:04:05"), m.Kind, m.ChatJID)
		log.Debugf("  %s from %s: %q", m.ID, m.Sender, short(m.Text))
		c.afterLive(m)
	}
	return true
}

// sent stores a message an account just sent. The message is out, so a failure here is only logged.
func (c *Connector) sent(ctx context.Context, log waLog.Logger, m *Message) {
	if err := c.store.SaveMessage(ctx, m); err != nil {
		log.Warnf("Sent %s, but saving it failed: %v", m.ID, err)
	}
	if err := c.store.UpsertChat(ctx, m.Account, m.ChatJID, "", isGroupChat(m.ChatJID), m.Timestamp); err != nil {
		log.Warnf("Saving chat %s failed: %v", m.ChatJID, err)
	}
	log.Infof("Sent %s to %s", m.ID, m.ChatJID)
}
