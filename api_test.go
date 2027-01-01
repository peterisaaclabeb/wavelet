package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"wavelet/internal/media"
	"wavelet/internal/store"
	"wavelet/internal/storetest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// forEachDB runs fn with a fresh Connector that never goes online on SQLite, and on PostgreSQL when TEST_POSTGRES_URL is set
// (each test in a schema of its own).
func forEachDB(t *testing.T, fn func(t *testing.T, c *Connector)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, connectorOn(t, newSQLiteStore(t))) })
	t.Run("postgres", func(t *testing.T) {
		db, dialect, err := store.OpenDatabase(storetest.PostgresURL(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		fn(t, connectorOn(t, store.New(db, dialect)))
	})
}

func connectorOn(t *testing.T, st *Store) *Connector {
	t.Helper()
	if err := st.Init(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	return &Connector{base: context.Background(), startLoop: func(func()) {}, store: st, log: waLog.Noop, media: media.New(t.TempDir(), ""),
		autoDownload: map[string]bool{}}
}

// apiFixture is a Connector with a fake WhatsApp and a fake Telegram account and a few messages.
type apiFixture struct {
	c      *Connector
	wa, tg *fakeAccount
	srv    *httptest.Server
}

func newAPIFixture(t *testing.T, c *Connector) *apiFixture {
	t.Helper()
	ctx := context.Background()
	f := &apiFixture{c: c, wa: &fakeAccount{name: "447700900111", network: netWhatsApp},
		tg: &fakeAccount{name: "tg:447700900333", network: netTelegram}}
	c.accounts = []Account{f.wa, f.tg}
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for _, m := range []*Message{
		{Account: f.wa.name, ChatJID: "447700900222@s.whatsapp.net", ID: "W1", Timestamp: t0, Kind: "text", Text: "hello there"},
		{Account: f.wa.name, ChatJID: "447700900222@s.whatsapp.net", ID: "W2", Timestamp: t0.Add(time.Minute), Kind: "image",
			MediaType: "image", Mimetype: "image/jpeg", Text: "a caption"},
		{Account: f.tg.name, ChatJID: "tg:500", ID: "7", Timestamp: t0.Add(2 * time.Minute), Kind: "voice",
			MediaType: "audio", Mimetype: "audio/ogg"},
	} {
		m.Network = networkOf(m.Account)
		if err := c.store.SaveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := c.store.UpsertChat(ctx, m.Account, m.ChatJID, "Chat "+m.ChatJID, false, m.Timestamp); err != nil {
			t.Fatal(err)
		}
	}
	f.srv = httptest.NewServer(protect(routes(c), nil, ""))
	t.Cleanup(f.srv.Close)
	return f
}

// call sends a request and returns the status and the raw body, which must be valid when it says it is JSON. A
// media file's answer also returns its content type and disposition, as a first line "<type> | <disposition>".
func (f *apiFixture) call(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ctype := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ctype, "application/json") && !json.Valid(raw) {
		t.Fatalf("%s %s: body isn't JSON: %s", method, path, raw)
	}
	if strings.HasSuffix(strings.Split(path, "?")[0], "/media") && resp.StatusCode == 200 {
		return resp.StatusCode, ctype + " | " + resp.Header.Get("Content-Disposition") + "\n" + string(raw)
	}
	return resp.StatusCode, string(raw)
}

// items is the length of a JSON array answer (-1 if it isn't one).
func items(raw string) int {
	var arr []json.RawMessage
	if json.Unmarshal([]byte(raw), &arr) != nil {
		return -1
	}
	return len(arr)
}

// These lock in today's behaviour of every route (status codes and body shapes) before the refactor. A deliberate
// change of behaviour updates them in its own commit.
func TestAPIRoutes(t *testing.T) {
	forEachDB(t, func(t *testing.T, c *Connector) {
		f := newAPIFixture(t, c)
		for _, tc := range []struct {
			method, path, body string
			code               int
			want               []string // substrings of the raw JSON
			count              int      // for array answers: the length (-1 = don't check)
		}{
			{"GET", "/api/health", "", 200, []string{`"ok":true`}, -1},
			{"GET", "/api/status", "", 200, []string{`"account":"447700900111"`, `"account":"tg:447700900333"`, `"linked":true`}, -1},
			{"GET", "/api/settings", "", 200, []string{`"read_only":false`}, -1},
			{"GET", "/api/accounts", "", 200, []string{`447700900111`, `tg:447700900333`}, 2},
			{"GET", "/api/accounts/+44%207700%20900111", "", 200, []string{`"account":"447700900111"`}, -1},
			{"GET", "/api/accounts/447700900999", "", 404, []string{`"error":"no such account`}, -1},

			{"GET", "/api/chats", "", 200, []string{`447700900222@s.whatsapp.net`, `tg:500`}, 2},
			{"GET", "/api/chats?network=telegram", "", 200, []string{`tg:500`}, 1},
			{"GET", "/api/chats?account=447700900111", "", 200, []string{`447700900222@s.whatsapp.net`}, 1},
			{"GET", "/api/messages", "", 200, []string{`"id":"W1"`, `"id":"7"`}, 3},
			{"GET", "/api/messages?chat=447700900222@s.whatsapp.net&order=newest&limit=1", "", 200, []string{`"id":"W2"`}, 1},
			{"GET", "/api/messages?q=CAPTION", "", 200, []string{`"id":"W2"`}, 1},
			{"GET", "/api/messages?network=telegram", "", 200, []string{`"kind":"voice"`}, 1},
			{"GET", "/api/messages?after=2026-12-21T10:00:30Z&before=2026-12-21T10:01:30Z", "", 200, []string{`"id":"W2"`}, 1},
			{"GET", "/api/messages?after=yesterday", "", 400, []string{`"error"`}, -1},

			{"POST", "/api/download", `{"chat":"447700900222@s.whatsapp.net","id":"W2"}`, 200, []string{`"success":true`, `W2.jpg`}, -1},
			{"POST", "/api/download", `{"chat_jid":"447700900222@s.whatsapp.net","message_id":"W2"}`, 200, []string{`"success":true`}, -1},
			{"POST", "/api/download", `{"chat":"447700900222@s.whatsapp.net","id":"W1"}`, 400, []string{`"success":false`, `no downloadable media`}, -1},
			{"POST", "/api/download", `{"chat":"447700900222@s.whatsapp.net","id":"NOPE"}`, 404, []string{`"success":false`, `not found`}, -1},
			{"POST", "/api/transcribe", `{"chat":"tg:500","id":"7"}`, 501, []string{`"success":false`, `TRANSCRIBE_URL`}, -1},

			{"POST", "/api/send", `{"to":"+447700900222","text":"hi"}`, 200, []string{`"success":true`, `"account":"447700900111"`}, -1},
			{"POST", "/api/send", `{"to":"+44 7700 900-222","text":"spaced"}`, 200, []string{`"success":true`}, -1},
			{"POST", "/api/send", `{"to":"call me","text":"x"}`, 400, []string{`not a phone number`}, -1},
			{"POST", "/api/send", `{"recipient":"447700900222","message":"old names"}`, 200, []string{`"success":true`}, -1},
			{"POST", "/api/send", `{"to":"tg:500","text":"hi"}`, 200, []string{`"account":"tg:447700900333"`}, -1},
			{"POST", "/api/send", `{"to":"status@broadcast","text":"hi"}`, 400, []string{`"success":false`, `only to people and groups`}, -1},
			{"POST", "/api/send", `{"to":"447700900222","text":"  "}`, 400, []string{`empty message`}, -1},

			// one chat, one message
			{"GET", "/api/chats/447700900222@s.whatsapp.net", "", 200, []string{`"jid":"447700900222@s.whatsapp.net"`, `"account":"447700900111"`}, -1},
			{"GET", "/api/chats/+44%207700%20900222", "", 200, []string{`"jid":"447700900222@s.whatsapp.net"`}, -1},
			{"GET", "/api/chats/447700900999@s.whatsapp.net", "", 404, []string{`not found`}, -1},
			{"GET", "/api/chats/tg:500/messages", "", 200, []string{`"id":"7"`, `"id":"SENT1"`}, 2},
			{"GET", "/api/chats/447700900222@s.whatsapp.net/messages?limit=1", "", 200, []string{`"id":"W1"`}, 1},
			{"GET", "/api/messages/447700900222@s.whatsapp.net/W1", "", 200, []string{`"text":"hello there"`}, -1},
			{"GET", "/api/messages/447700900222@s.whatsapp.net/NOPE", "", 404, []string{`not found`}, -1},
			{"GET", "/api/messages/447700900222@s.whatsapp.net/W2/media", "", 200, []string{"image/jpeg | inline; filename=W2.jpg\nmedia of W2"}, -1},
			{"GET", "/api/messages/447700900222@s.whatsapp.net/W2/media?download=1", "", 200, []string{`attachment; filename=W2.jpg`}, -1},
			{"GET", "/api/messages/447700900222@s.whatsapp.net/W1/media", "", 400, []string{`no downloadable media`}, -1},
			{"GET", "/api/chats/447700900222@s.whatsapp.net/export", "", 200, []string{`{"chat":{`, `"messages":[`, `"id":"W1"`, `"id":"W2"`}, -1},
			{"GET", "/api/chats/447700900222@s.whatsapp.net/export?format=text", "", 200, []string{`: hello there`, `<image> a caption`}, -1},
			{"GET", "/api/chats/447700900222@s.whatsapp.net/export?format=xml", "", 400, []string{`unknown format`}, -1},
			{"GET", "/api/chats/447700900999@s.whatsapp.net/export", "", 404, []string{`not found`}, -1},
			{"POST", "/api/chats/447700900222@s.whatsapp.net/history", `{"count":20}`, 202, []string{`"requested":20`, `"account":"447700900111"`}, -1},
			// settings that change while running
			{"PATCH", "/api/settings", `{"read_only":true,"auto_download_chats":["+44 7700 900333","tg:-456"]}`, 200,
				[]string{`"read_only":true`, `"447700900333@s.whatsapp.net"`, `"tg:-456"`, `"changed_over_api":["auto_download_chats","read_only"]`}, -1},
			{"POST", "/api/send", `{"to":"447700900222","text":"not now"}`, 403, []string{`READ_ONLY`}, -1},
			{"GET", "/api/status", "", 200, []string{`"read_only":true`}, -1},
			{"PATCH", "/api/settings", `{"send_allow":["tg:500"],"auto_download_chats":[]}`, 400, []string{`send_allow is gone`}, -1},
			{"PATCH", "/api/settings", `{}`, 400, []string{`nothing to change`}, -1},
			{"PATCH", "/api/settings", `{"auto_download_chats":["call me"]}`, 400, []string{`not a phone number`}, -1},
			{"POST", "/api/settings/reset", `{}`, 200, []string{`"read_only":false`, `"auto_download_chats":[]`}, -1},
			{"POST", "/api/accounts/447700900111/relink", `{}`, 200, []string{`"ok":true`}, -1},
			{"POST", "/api/relink", `{"account":"447700900111"}`, 200, []string{`"ok":true`}, -1},
			{"POST", "/api/accounts/447700900111/code", `{"code":"12345"}`, 400, []string{`is a WhatsApp account`}, -1},
			{"POST", "/api/accounts/447700900999/code", `{"code":"12345"}`, 404, []string{`no such account`}, -1},
			{"POST", "/api/accounts", `{"network":"fax"}`, 400, []string{`unknown network`}, -1},
			{"DELETE", "/api/accounts/447700900999", "", 404, []string{`no such account`}, -1},
		} {
			code, raw := f.call(t, tc.method, tc.path, tc.body)
			if code != tc.code {
				t.Errorf("%s %s %s: status %d, want %d (%s)", tc.method, tc.path, tc.body, code, tc.code, raw)
				continue
			}
			for _, w := range tc.want {
				if !strings.Contains(raw, w) {
					t.Errorf("%s %s %s: body lacks %s: %s", tc.method, tc.path, tc.body, w, raw)
				}
			}
			if n := items(raw); tc.count >= 0 && n != tc.count {
				t.Errorf("%s %s: %d items, want %d: %s", tc.method, tc.path, n, tc.count, raw)
			}
		}
		if f.wa.relinked == 0 {
			t.Error("relink didn't reach the account")
		}
		if len(f.wa.sent) == 0 || f.wa.sent[0] != "447700900222@s.whatsapp.net: hi" {
			t.Errorf("WhatsApp sends: %q", f.wa.sent)
		}
		if len(f.tg.sent) != 1 || f.tg.sent[0] != "tg:500: hi" {
			t.Errorf("Telegram sends: %q", f.tg.sent)
		}

		code, _ := f.call(t, "DELETE", "/api/accounts/447700900111", "")
		if code != 200 || !f.wa.unlinked || len(c.Accounts()) != 1 {
			t.Errorf("unlink: status %d, unlinked %v, %d accounts left", code, f.wa.unlinked, len(c.Accounts()))
		}
		if code, raw := f.call(t, "GET", "/api/messages?account=447700900111", ""); code != 200 || items(raw) != 5 {
			t.Errorf("after unlinking, its messages: status %d, %s, want all 5 kept (2 received, 3 sent)", code, raw)
		}
	})
}

// Every MCP tool, on both databases, against the same fixture as the HTTP routes.
func TestMCPTools(t *testing.T) {
	forEachDB(t, func(t *testing.T, c *Connector) {
		f := newAPIFixture(t, c)
		ctx := context.Background()
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.srv.URL + "/mcp"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		call := func(name string, args map[string]any) (string, bool) {
			t.Helper()
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			b, _ := json.Marshal(res.StructuredContent)
			if res.IsError {
				b, _ = json.Marshal(res.Content)
			}
			return string(b), res.IsError
		}
		for _, tc := range []struct {
			tool    string
			args    map[string]any
			isError bool
			want    []string
		}{
			{"status", nil, false, []string{`"account":"447700900111"`, `"account":"tg:447700900333"`}},
			{"list_chats", map[string]any{"network": "telegram"}, false, []string{`tg:500`}},
			{"list_chats", map[string]any{"query": "447700900222"}, false, []string{`447700900222@s.whatsapp.net`}},
			{"list_messages", map[string]any{"chat": "447700900222@s.whatsapp.net", "query": "caption"}, false, []string{`"id":"W2"`}},
			{"list_messages", map[string]any{"account": "tg:447700900333"}, false, []string{`"kind":"voice"`}},
			{"download_media", map[string]any{"chat": "447700900222@s.whatsapp.net", "ids": []string{"W2", "W1"}}, false,
				[]string{`W2.jpg`, `no downloadable media`}},
			{"transcribe", map[string]any{"chat": "tg:500", "ids": []string{"7"}}, false, []string{`"error"`}},
			{"get_message", map[string]any{"chat": "447700900222@s.whatsapp.net", "id": "W1"}, false, []string{`"text":"hello there"`}},
			{"get_message", map[string]any{"chat": "447700900222@s.whatsapp.net", "id": "NOPE"}, true, []string{`not found`}},
			{"fetch_older_messages", map[string]any{"chat": "447700900222@s.whatsapp.net", "count": 10}, false, []string{`"requested":10`}},
			{"fetch_older_messages", map[string]any{"chat": "447700900999@s.whatsapp.net"}, true, []string{`not found`}},
			{"send_message", map[string]any{"to": "447700900222", "text": "from mcp"}, false, []string{`"id":"SENT1"`}},
		} {
			got, isErr := call(tc.tool, tc.args)
			if isErr != tc.isError {
				t.Errorf("%s %v: error %v, want %v: %s", tc.tool, tc.args, isErr, tc.isError, got)
				continue
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("%s %v: lacks %s: %s", tc.tool, tc.args, w, got)
				}
			}
		}
		c.readOnly = true
		if got, isErr := call("send_message", map[string]any{"to": "447700900222", "text": "x"}); !isErr || !strings.Contains(got, "read-only") {
			t.Errorf("send while read-only: error %v: %s", isErr, got)
		}
		if got, _ := call("status", nil); !strings.Contains(got, `"read_only":true`) {
			t.Errorf("status while read-only: %s", got)
		}
		if len(f.wa.sent) != 1 || f.wa.sent[0] != "447700900222@s.whatsapp.net: from mcp" {
			t.Errorf("sends: %q", f.wa.sent)
		}
	})
}

func newSQLiteStore(t *testing.T) *Store {
	t.Helper()
	db, dialect, err := store.OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return store.New(db, dialect)
}
