package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Sending to Telegram chats, and downloading Telegram media.

// tgRPC is the part of Telegram's API that sending and downloading use (*tg.Client has it; tests fake it).
type tgRPC interface {
	MessagesSendMessage(ctx context.Context, req *tg.MessagesSendMessageRequest) (tg.UpdatesClass, error)
	MessagesGetMessages(ctx context.Context, id []tg.InputMessageClass) (tg.MessagesMessagesClass, error)
	ChannelsGetMessages(ctx context.Context, req *tg.ChannelsGetMessagesRequest) (tg.MessagesMessagesClass, error)
}

var tgChatRe = regexp.MustCompile(`^tg:-?[0-9]+$`)

// tgNormalizeChat reads a Telegram chat as people write it ("tg:123", "TG: -100789") and returns its stored ID.
func tgNormalizeChat(to string) (string, error) {
	chat := "tg:" + strings.ReplaceAll(strings.TrimSpace(to[3:]), " ", "")
	if !tgChatRe.MatchString(chat) {
		return "", fmt.Errorf("%q isn't a Telegram chat: use tg:123 (a person), tg:-456 (a group) or tg:-100789 (a supergroup or channel)", to)
	}
	return chat, nil
}

// tgChatPeer turns a stored chat ID back into a peer.
func tgChatPeer(chat string) (tg.PeerClass, error) {
	s := strings.TrimPrefix(chat, "tg:")
	switch {
	case strings.HasPrefix(s, "-100"):
		id, err := strconv.ParseInt(s[4:], 10, 64)
		return &tg.PeerChannel{ChannelID: id}, err
	case strings.HasPrefix(s, "-"):
		id, err := strconv.ParseInt(s[1:], 10, 64)
		return &tg.PeerChat{ChatID: id}, err
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return &tg.PeerUser{UserID: id}, err
}

var errTGUnknownPeer = errors.New("wavelet hasn't seen this Telegram chat yet (it learns a chat when a message " +
	"arrives in it or when it fetches history): it can't send to it until then")

// tgInputPeerFor is what Telegram needs to address a chat: users and channels need the access hash saved for them.
func (a *tgAccount) tgInputPeerFor(ctx context.Context, chat string) (tg.InputPeerClass, error) {
	p, err := tgChatPeer(chat)
	if err != nil {
		return nil, err
	}
	switch p := p.(type) {
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: p.ChatID}, nil
	case *tg.PeerUser:
		if p.UserID == a.self.Load() {
			return &tg.InputPeerSelf{}, nil
		}
		hash, ok, err := a.store.TGAccessHash(ctx, a.Name(), p.UserID)
		if err != nil || !ok {
			return nil, errors.Join(errTGUnknownPeer, err)
		}
		return &tg.InputPeerUser{UserID: p.UserID, AccessHash: hash}, nil
	case *tg.PeerChannel:
		hash, ok, err := a.store.TGAccessHash(ctx, a.Name(), tgChannelPeer(p.ChannelID))
		if err != nil || !ok {
			return nil, errors.Join(errTGUnknownPeer, err)
		}
		return &tg.InputPeerChannel{ChannelID: p.ChannelID, AccessHash: hash}, nil
	}
	return nil, errTGUnknownPeer
}

// saveAccessHashes remembers the access hashes of the users and channels in e (min ones can't be used to send).
func (a *tgAccount) saveAccessHashes(ctx context.Context, e tg.Entities) {
	for _, u := range e.Users {
		if !u.Min && u.AccessHash != 0 {
			_ = a.store.SetTGAccessHash(ctx, a.Name(), u.ID, u.AccessHash)
		}
	}
	for _, c := range e.Channels {
		if !c.Min && c.AccessHash != 0 {
			_ = a.store.SetTGAccessHash(ctx, a.Name(), tgChannelPeer(c.ID), c.AccessHash)
		}
	}
}

func (a *tgAccount) rpc() tgRPC {
	if a.testRPC != nil {
		return a.testRPC
	}
	if cl := a.api.Load(); cl != nil {
		return cl.API()
	}
	return nil
}

func randomID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]))
}

func (a *tgAccount) send(ctx context.Context, chat, text string) (*Message, error) {
	api := a.rpc()
	if api == nil {
		return nil, errors.New("not connected to Telegram")
	}
	peer, err := a.tgInputPeerFor(ctx, chat)
	if err != nil {
		return nil, err
	}
	rid := randomID()
	res, err := tgCall(ctx, func() (tg.UpdatesClass, error) {
		return api.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: peer, Message: text, RandomID: rid})
	})
	if err != nil {
		return nil, err
	}
	// Telegram answers with the new message's ID, either directly or among the updates the send caused.
	id, date := 0, time.Now().Unix()
	switch r := res.(type) {
	case *tg.UpdateShortSentMessage:
		id, date = r.ID, int64(r.Date)
	case *tg.Updates:
		id = tgSentID(r.Updates, rid)
	case *tg.UpdatesCombined:
		id = tgSentID(r.Updates, rid)
	}
	if g := a.gaps.Load(); g != nil {
		_ = g.Handle(ctx, res) // keeps the sync state in step (and may store the message, the same row)
	}
	if id == 0 {
		return nil, errors.New("sent, but Telegram didn't say which message it became")
	}
	msg := &Message{Account: a.Name(), ChatJID: chat, ID: strconv.Itoa(id), Sender: tgUserChat(a.self.Load()), FromMe: true,
		Timestamp: time.Unix(date, 0).UTC(), Kind: "text", Text: text}
	if err := a.store.SaveMessage(ctx, msg); err != nil {
		a.lg().Warnf("Sent, but saving it failed: %v", err)
	}
	p, _ := tgChatPeer(chat)
	_, isUser := p.(*tg.PeerUser)
	_ = a.store.UpsertChat(ctx, a.Name(), chat, "", !isUser, msg.Timestamp)
	a.lg().Infof("Sent %s to %s", msg.ID, chat)
	return msg, nil
}

func tgSentID(us []tg.UpdateClass, rid int64) int {
	for _, u := range us {
		if u, ok := u.(*tg.UpdateMessageID); ok && u.RandomID == rid {
			return u.ID
		}
	}
	return 0
}

// ---------- media ----------

func tgDecode(raw []byte) (*tg.Message, error) {
	var msg tg.Message
	if err := msg.Decode(&bin.Buffer{Buf: raw}); err != nil {
		return nil, fmt.Errorf("reading the stored message: %w", err)
	}
	return &msg, nil
}

// tgFileLocation is where a message's photo (its largest size) or document can be downloaded from.
func tgFileLocation(msg *tg.Message) (tg.InputFileLocationClass, bool) {
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		photo, ok := m.Photo.(*tg.Photo)
		if !ok {
			return nil, false
		}
		best, bestSize := "", -1
		for _, s := range photo.Sizes {
			switch s := s.(type) {
			case *tg.PhotoSize:
				if s.Size > bestSize {
					best, bestSize = s.Type, s.Size
				}
			case *tg.PhotoSizeProgressive:
				if n := len(s.Sizes); n > 0 && s.Sizes[n-1] > bestSize {
					best, bestSize = s.Type, s.Sizes[n-1]
				}
			}
		}
		if best == "" {
			return nil, false
		}
		return &tg.InputPhotoFileLocation{ID: photo.ID, AccessHash: photo.AccessHash, FileReference: photo.FileReference,
			ThumbSize: best}, true
	case *tg.MessageMediaDocument:
		doc, ok := m.Document.(*tg.Document)
		if !ok {
			return nil, false
		}
		return &tg.InputDocumentFileLocation{ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference}, true
	}
	return nil, false
}

// tgRefetch gets a message again from Telegram, for a fresh file reference (they expire after a while).
func (a *tgAccount) tgRefetch(ctx context.Context, api tgRPC, m *Message) (*tg.Message, error) {
	id, err := strconv.Atoi(m.ID)
	if err != nil {
		return nil, err
	}
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var res tg.MessagesMessagesClass
	if strings.HasPrefix(m.ChatJID, "tg:-100") {
		in, err := a.tgInputPeerFor(ctx, m.ChatJID)
		if err != nil {
			return nil, err
		}
		ch := in.(*tg.InputPeerChannel)
		res, err = tgCall(ctx, func() (tg.MessagesMessagesClass, error) {
			return api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
				Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash}, ID: ids})
		})
		if err != nil {
			return nil, err
		}
	} else if res, err = tgCall(ctx, func() (tg.MessagesMessagesClass, error) { return api.MessagesGetMessages(ctx, ids) }); err != nil {
		return nil, err
	}
	var msgs []tg.MessageClass
	switch r := res.(type) {
	case *tg.MessagesMessages:
		msgs = r.Messages
	case *tg.MessagesMessagesSlice:
		msgs = r.Messages
	case *tg.MessagesChannelMessages:
		msgs = r.Messages
	}
	for _, mc := range msgs {
		if msg, ok := mc.(*tg.Message); ok && msg.ID == id {
			var b bin.Buffer
			if err := msg.Encode(&b); err == nil {
				m.Raw = b.Copy()
				_ = a.store.SaveMessage(ctx, m)
			}
			return msg, nil
		}
	}
	return nil, errors.New("telegram no longer has this message")
}

func (a *tgAccount) download(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error {
	if a.testDownload != nil {
		return a.testDownload(ctx, loc, w)
	}
	cl := a.api.Load()
	if cl == nil {
		return errors.New("not connected to Telegram")
	}
	_, err := cl.Download(loc).Stream(ctx, w)
	return err
}

func (a *tgAccount) fetchMedia(ctx context.Context, m *Message, f *os.File) error {
	msg, err := tgDecode(m.Raw)
	if err != nil {
		return err
	}
	loc, ok := tgFileLocation(msg)
	if !ok {
		return errNoMedia
	}
	err = a.download(ctx, loc, f)
	if tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") {
		api := a.rpc()
		if api == nil {
			return err
		}
		if msg, err = a.tgRefetch(ctx, api, m); err != nil {
			return err
		}
		if loc, ok = tgFileLocation(msg); !ok {
			return errNoMedia
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		err = a.download(ctx, loc, f)
	}
	if err != nil {
		return fmt.Errorf("telegram download failed: %w", err)
	}
	return nil
}
