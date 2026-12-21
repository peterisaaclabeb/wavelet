package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// forEachDB runs fn with a fresh offline Connector on SQLite, and on PostgreSQL when TEST_POSTGRES_URL is set
// (an empty, throwaway database: its tables are dropped).
func forEachDB(t *testing.T, fn func(t *testing.T, c *Connector)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, connectorOn(t, newSQLiteStore(t))) })
	t.Run("postgres", func(t *testing.T) {
		url := os.Getenv("TEST_POSTGRES_URL")
		if url == "" {
			t.Skip("TEST_POSTGRES_URL not set")
		}
		db, dialect, err := OpenDatabase(url)
		if err != nil {
			t.Fatal(err)
		}
		dropTables(db)
		t.Cleanup(func() { dropTables(db); db.Close() })
		fn(t, connectorOn(t, &Store{db: db, sqlite: dialect == "sqlite3"}))
	})
}

func connectorOn(t *testing.T, st *Store) *Connector {
	t.Helper()
	if err := st.Init(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	return &Connector{base: context.Background(), offline: true, store: st, log: waLog.Noop, mediaDir: t.TempDir(),
		sendAllow: set("447700900222@s.whatsapp.net,tg:500"), autoDownload: map[string]bool{}}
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

// call sends a request and returns the status and the raw body, which must be JSON.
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
	if !json.Valid(raw) {
		t.Fatalf("%s %s: body isn't JSON: %s", method, path, raw)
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
			{"GET", "/api/settings", "", 200, []string{`"send_allow"`}, -1},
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
			{"POST", "/api/download", `{"chat":"447700900222@s.whatsapp.net","id":"NOPE"}`, 400, []string{`"success":false`, `not found`}, -1},
			{"POST", "/api/transcribe", `{"chat":"tg:500","id":"7"}`, 400, []string{`"success":false`}, -1},

			{"POST", "/api/send", `{"to":"+447700900222","text":"hi"}`, 200, []string{`"success":true`, `"account":"447700900111"`}, -1},
			{"POST", "/api/send", `{"to":"+44 7700 900-222","text":"spaced"}`, 200, []string{`"success":true`}, -1},
			{"POST", "/api/send", `{"to":"call me","text":"x"}`, 400, []string{`not a phone number`}, -1},
			{"POST", "/api/send", `{"recipient":"447700900222","message":"old names"}`, 200, []string{`"success":true`}, -1},
			{"POST", "/api/send", `{"to":"tg:500","text":"hi"}`, 200, []string{`"account":"tg:447700900333"`}, -1},
			{"POST", "/api/send", `{"to":"447700900444","text":"hi"}`, 400, []string{`"success":false`}, -1},
			{"POST", "/api/send", `{"to":"447700900222","text":"  "}`, 400, []string{`empty message`}, -1},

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
		if code, raw := f.call(t, "GET", "/api/messages?account=447700900111", ""); code != 200 || items(raw) != 2 {
			t.Errorf("after unlinking, its messages: status %d, %s, want both kept", code, raw)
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
			{"send_message", map[string]any{"to": "447700900222", "text": "from mcp"}, false, []string{`"id":"SENT1"`}},
			{"send_message", map[string]any{"to": "447700900444", "text": "x"}, true, []string{`not allowed`}},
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
		if len(f.wa.sent) != 1 || f.wa.sent[0] != "447700900222@s.whatsapp.net: from mcp" {
			t.Errorf("sends: %q", f.wa.sent)
		}
	})
}

func newSQLiteStore(t *testing.T) *Store {
	t.Helper()
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Store{db: db, sqlite: dialect == "sqlite3"}
}
