package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Telegram doesn't push your history when you log in (WhatsApp does). So after the first login Wavelet lists your
// chats and fetches the latest TELEGRAM_HISTORY messages of each, slowly, in the background. Fetching fast with a
// brand-new API ID is the most common reason Telegram restricts an account, so it pauses between requests and waits
// out FLOOD_WAIT errors.

// tgHistoryAPI is the part of Telegram's API that fetching history uses (*tg.Client has it; tests fake it).
type tgHistoryAPI interface {
	MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error)
	MessagesGetHistory(ctx context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error)
}

// tgDialog is one chat in the chat list.
type tgDialog struct {
	peer  tg.PeerClass
	input tg.InputPeerClass
	name  string
	group bool
	last  time.Time
}

// tgInputPeer is what Telegram needs to name a chat in a request (users and channels need their access hash).
func tgInputPeer(e tg.Entities, p tg.PeerClass) (tg.InputPeerClass, bool) {
	switch p := p.(type) {
	case *tg.PeerUser:
		if u := e.Users[p.UserID]; u != nil {
			return &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}, true
		}
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: p.ChatID}, true
	case *tg.PeerChannel:
		if c := e.Channels[p.ChannelID]; c != nil {
			return &tg.InputPeerChannel{ChannelID: c.ID, AccessHash: c.AccessHash}, true
		}
	}
	return nil, false
}

// tgCall runs a request, waiting out Telegram's FLOOD_WAIT ("too many requests, wait n seconds") and retrying.
func tgCall[T any](ctx context.Context, f func() (T, error)) (T, error) {
	for {
		v, err := f()
		if retry, err := tgerr.FloodWait(ctx, err); !retry {
			return v, err
		}
	}
}

// tgDialogs lists the chats (the main list and the archive), with their names. Broadcast channels are left out
// unless TELEGRAM_CHANNELS is on.
func (a *tgAccount) tgDialogs(ctx context.Context, api tgHistoryAPI) ([]tgDialog, error) {
	var out []tgDialog
	seen := map[string]bool{}
	for _, folder := range []int{0, 1} {
		req := &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 100}
		if folder != 0 {
			req.SetFolderID(folder)
		}
		for page := 0; page < 100; page++ {
			res, err := tgCall(ctx, func() (tg.MessagesDialogsClass, error) { return api.MessagesGetDialogs(ctx, req) })
			if err != nil {
				return out, err
			}
			var dialogs []tg.DialogClass
			var msgs []tg.MessageClass
			var e tg.Entities
			more := false
			switch r := res.(type) {
			case *tg.MessagesDialogs:
				dialogs, msgs, e = r.Dialogs, r.Messages, tg.EntitiesFrom(r.Users, r.Chats)
			case *tg.MessagesDialogsSlice:
				dialogs, msgs, e = r.Dialogs, r.Messages, tg.EntitiesFrom(r.Users, r.Chats)
				more = true
			}
			a.saveAccessHashes(ctx, e) // so Wavelet can send to these chats
			dates := map[string]int{}
			for _, m := range msgs {
				if m, ok := m.(*tg.Message); ok {
					dates[tgPeerChat(m.PeerID)+"/"+fmt.Sprint(m.ID)] = m.Date
				}
			}
			added := 0
			var lastInput tg.InputPeerClass
			var lastID, lastDate int
			for _, dc := range dialogs {
				d, ok := dc.(*tg.Dialog)
				if !ok {
					continue // a folder, not a chat
				}
				chat := tgPeerChat(d.Peer)
				input, ok := tgInputPeer(e, d.Peer)
				if chat == "" || !ok {
					continue
				}
				date := dates[chat+"/"+fmt.Sprint(d.TopMessage)]
				lastInput, lastID, lastDate = input, d.TopMessage, date
				if seen[chat] {
					continue
				}
				seen[chat] = true
				added++
				if ch, ok := d.Peer.(*tg.PeerChannel); ok {
					if c := e.Channels[ch.ChannelID]; c != nil && c.Broadcast && !a.tgChannels {
						continue
					}
				}
				td := tgDialog{peer: d.Peer, input: input, name: tgPeerName(e, d.Peer)}
				_, isUser := d.Peer.(*tg.PeerUser)
				td.group = !isUser
				if date != 0 {
					td.last = time.Unix(int64(date), 0).UTC()
				}
				out = append(out, td)
			}
			if !more || added == 0 || lastInput == nil {
				break
			}
			req.OffsetPeer, req.OffsetID, req.OffsetDate = lastInput, lastID, lastDate
			sleepCtx(ctx, a.historyPause)
		}
	}
	return out, nil
}

// tgChatHistory fetches up to limit of a chat's messages older than message before (0: its latest ones), newest
// first, and stores them. It returns how many it stored.
func (a *tgAccount) tgChatHistory(ctx context.Context, api tgHistoryAPI, peer tg.InputPeerClass, before, limit int) (int, error) {
	offset, got, stored := before, 0, 0
	for got < limit {
		n := min(100, limit-got)
		req := &tg.MessagesGetHistoryRequest{Peer: peer, OffsetID: offset, Limit: n}
		res, err := tgCall(ctx, func() (tg.MessagesMessagesClass, error) { return api.MessagesGetHistory(ctx, req) })
		if err != nil {
			return stored, err
		}
		var msgs []tg.MessageClass
		var e tg.Entities
		switch r := res.(type) {
		case *tg.MessagesMessages:
			msgs, e = r.Messages, tg.EntitiesFrom(r.Users, r.Chats)
		case *tg.MessagesMessagesSlice:
			msgs, e = r.Messages, tg.EntitiesFrom(r.Users, r.Chats)
		case *tg.MessagesChannelMessages:
			msgs, e = r.Messages, tg.EntitiesFrom(r.Users, r.Chats)
		}
		a.saveAccessHashes(ctx, e)
		for _, mc := range msgs {
			if m, ok := a.tgMessage(e, mc); ok {
				if err := a.store.SaveMessage(ctx, m); err != nil {
					return stored, err
				}
				stored++
			}
			if id := mc.GetID(); offset == 0 || id < offset {
				offset = id
			}
		}
		got += len(msgs)
		if len(msgs) < n {
			break // the start of the chat
		}
		sleepCtx(ctx, a.historyPause)
	}
	return stored, nil
}

// fetchOlder gets older messages of one chat on request (see Connector.FetchOlder).
func (a *tgAccount) fetchOlder(ctx context.Context, chat string, oldest *Message, count int) (HistoryResult, error) {
	api, _ := a.rpc().(tgHistoryAPI)
	if api == nil {
		return HistoryResult{}, mark(errors.New("not connected to Telegram"), errNotConnected)
	}
	peer, err := a.tgInputPeerFor(ctx, chat)
	if err != nil {
		return HistoryResult{}, err
	}
	before := 0
	if oldest != nil {
		before, _ = strconv.Atoi(oldest.ID)
	}
	n, err := a.tgChatHistory(ctx, api, peer, before, count)
	return HistoryResult{Fetched: n}, err
}

// fetchHistory runs after every login. It refreshes the chat list (names change, and live updates often come without
// them): one request per 100 chats. Then, once per account, it fetches each chat's latest messages. If Wavelet stops
// halfway, the next login carries on with the chats not fetched yet.
func (a *tgAccount) fetchHistory(ctx context.Context, api tgHistoryAPI) {
	name := a.Name()
	log := a.lg()
	dialogs, err := a.tgDialogs(ctx, api)
	if err != nil {
		if ctx.Err() == nil {
			log.Warnf("Listing Telegram chats failed (trying again after the next reconnect): %v", err)
		}
		return
	}
	nameless := 0
	for _, d := range dialogs {
		chat := tgPeerChat(d.peer)
		if d.name == "" {
			nameless++
		}
		if err := a.store.UpsertChat(ctx, name, chat, d.name, d.group, d.last); err != nil {
			log.Warnf("Saving chat %s: %v", chat, err)
		}
	}
	if nameless > 0 {
		log.Infof("Telegram gave no name for %d of %d chats", nameless, len(dialogs))
	}

	// The state is "done", or the chats already fetched ("partial:tg:1,tg:-2,…") when Wavelet stopped halfway.
	state, err := a.store.GetState(ctx, tgHistoryKey(name))
	if err != nil {
		log.Warnf("Not fetching older messages: reading how far it got: %v", err)
		return
	}
	if state == "done" {
		return
	}
	limit := a.tgHistory
	if limit <= 0 {
		_ = a.store.SetState(ctx, tgHistoryKey(name), "done")
		return
	}
	fetched := map[string]bool{}
	var fetchedList []string
	if rest, ok := strings.CutPrefix(state, "partial:"); ok && rest != "" {
		fetchedList = strings.Split(rest, ",")
		for _, c := range fetchedList {
			fetched[c] = true
		}
	}
	a.setHistory(len(fetched), len(dialogs))
	if len(fetched) > 0 {
		log.Infof("Fetching the latest %d messages of %d chats (%d done before the last restart)", limit, len(dialogs), len(fetched))
	} else {
		log.Infof("Fetching the latest %d messages of %d chats", limit, len(dialogs))
	}
	done := len(fetched)
	for _, d := range dialogs {
		chat := tgPeerChat(d.peer)
		if fetched[chat] {
			continue
		}
		if _, err := a.tgChatHistory(ctx, api, d.input, 0, limit); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, context.Canceled) {
				log.Warnf("History of %s: %v", chat, err) // e.g. a chat we were removed from: carry on
			}
		}
		fetchedList = append(fetchedList, chat)
		_ = a.store.SetState(ctx, tgHistoryKey(name), "partial:"+strings.Join(fetchedList, ","))
		done++
		a.setHistory(done, len(dialogs))
		sleepCtx(ctx, a.historyPause)
	}
	if ctx.Err() == nil {
		_ = a.store.SetState(ctx, tgHistoryKey(name), "done")
		log.Infof("Fetched the history of %d chats", len(dialogs))
	}
}

func (a *tgAccount) setHistory(done, total int) {
	a.mu.Lock()
	a.histDone, a.histTotal = done, total
	a.mu.Unlock()
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
