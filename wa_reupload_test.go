package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var testMediaKey = []byte("0123456789abcdef0123456789abcdef")

// phoneAnswer is the encrypted answer a phone sends to a media retry request.
func phoneAnswer(t *testing.T, id string, n *waMmsRetry.MediaRetryNotification) *events.MediaRetry {
	t.Helper()
	plain, err := proto.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	iv := []byte("123456789012")
	key := hkdfutil.SHA256(testMediaKey, nil, []byte("WhatsApp Media Retry Notification"), 32)
	enc, err := gcmutil.Encrypt(key, iv, plain, []byte(id))
	if err != nil {
		t.Fatal(err)
	}
	return &events.MediaRetry{MessageID: id, IV: iv, Ciphertext: enc}
}

func TestReupload(t *testing.T) {
	success := waMmsRetry.MediaRetryNotification_SUCCESS.Enum()
	notFound := waMmsRetry.MediaRetryNotification_NOT_FOUND.Enum()
	for _, tc := range []struct {
		name     string
		answer   func(t *testing.T) *events.MediaRetry
		sendErr  error
		wantPath string
		wantErr  string
	}{
		{name: "uploaded again", wantPath: "/new", answer: func(t *testing.T) *events.MediaRetry {
			return phoneAnswer(t, "IMG1", &waMmsRetry.MediaRetryNotification{Result: success, DirectPath: proto.String("/new")})
		}},
		{name: "not on the phone", wantErr: "no longer has it either", answer: func(t *testing.T) *events.MediaRetry {
			return phoneAnswer(t, "IMG1", &waMmsRetry.MediaRetryNotification{Result: notFound})
		}},
		{name: "not on the phone, unencrypted answer", wantErr: "no longer has it either", answer: func(*testing.T) *events.MediaRetry {
			return &events.MediaRetry{MessageID: "IMG1", Error: &events.MediaRetryError{Code: 2}}
		}},
		{name: "answer about another message", wantErr: "didn't answer", answer: func(t *testing.T) *events.MediaRetry {
			return phoneAnswer(t, "OTHER", &waMmsRetry.MediaRetryNotification{Result: success, DirectPath: proto.String("/other")})
		}},
		{name: "no answer", wantErr: "didn't answer"},
		{name: "not sent", wantErr: "websocket", sendErr: errors.New("websocket closed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &waAccount{log: waLog.Noop}
			m := &Message{ChatJID: "120363000000000001@g.us", ID: "IMG1", Sender: "447700900222@s.whatsapp.net"}
			send := func(_ context.Context, info *types.MessageInfo, key []byte) error {
				if info.ID != m.ID || info.Chat.String() != m.ChatJID || !info.IsGroup || info.Sender.String() != m.Sender ||
					string(key) != string(testMediaKey) {
					t.Errorf("asked for %+v with key %q", info, key)
				}
				if tc.answer != nil {
					a.handle(tc.answer(t))
					a.handle(tc.answer(t)) // a repeated answer must not block the event handler
				}
				return tc.sendErr
			}
			path, err := a.reupload(context.Background(), m, testMediaKey, 50*time.Millisecond, send)
			if path != tc.wantPath {
				t.Errorf("path %q, want %q", path, tc.wantPath)
			}
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err %v, want %q", err, tc.wantErr)
			}
			if _, waiting := a.reuploads.Load(m.ID); waiting {
				t.Error("still waiting for the phone afterwards")
			}
		})
	}
}

func TestFetchOrReupload(t *testing.T) {
	gone := whatsmeow.ErrMediaDownloadFailedWith403
	for _, tc := range []struct {
		name        string
		key         []byte
		first       error
		reuploadErr error
		wantAsked   bool
		wantBody    string
		wantErr     string
	}{
		{name: "still on the servers", key: testMediaKey, wantBody: "photo"},
		{name: "expired", key: testMediaKey, first: gone, wantAsked: true, wantBody: "photo"},
		{name: "expired and not on the phone", key: testMediaKey, first: gone, reuploadErr: errors.New("not there"), wantAsked: true, wantErr: "not there"},
		{name: "expired, no key to ask with", first: gone, wantErr: "no longer has this file"},
		{name: "network trouble", key: testMediaKey, first: errors.New("connection reset"), wantErr: "connection reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			asked := false
			err = fetchOrReupload(&waE2E.ImageMessage{MediaKey: tc.key, DirectPath: proto.String("/old")}, f,
				func(m whatsmeow.DownloadableMessage, f *os.File) error {
					if m.GetDirectPath() == "/old" && tc.first != nil {
						_, _ = f.WriteString("part of an error page")
						return tc.first
					}
					_, err := f.WriteString("photo")
					return err
				},
				func([]byte) (string, error) { asked = true; return "/new", tc.reuploadErr })
			if asked != tc.wantAsked {
				t.Errorf("asked the phone: %v, want %v", asked, tc.wantAsked)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
				if errors.Is(tc.first, gone) && !errors.Is(err, errNotFound) {
					t.Errorf("%v isn't a not-found error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.Seek(0, io.SeekStart)
			if got, _ := io.ReadAll(f); string(got) != tc.wantBody {
				t.Errorf("file holds %q, want %q", got, tc.wantBody)
			}
		})
	}
}
