package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"wavelet/internal/core"
	"wavelet/internal/storetest"
)

// Runs against SQLite in a temp folder. Set TEST_POSTGRES_URL to run the same checks on PostgreSQL too.
func TestStoreSQLite(t *testing.T) {
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testStore(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func TestStorePostgres(t *testing.T) {
	db, dialect, err := OpenDatabase(storetest.PostgresURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testStore(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func testStore(t *testing.T, s *Store) {
	ctx := context.Background()
	if err := s.Init(ctx, ""); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 17, 20, 24, 0, 0, time.FixedZone("EET", 2*3600))
	chat := "123@g.us"
	if err := s.UpsertChat(ctx, "1", chat, "", true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertChat(ctx, "1", chat, "Work", true, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertChat(ctx, "1", chat, "", true, t0.Add(-time.Hour)); err != nil { // older time, no name
		t.Fatal(err)
	}
	for i, txt := range []string{"photo caption", "", "price 335"} {
		m := &core.Message{Account: "1", ChatJID: chat, ID: string(rune('A' + i)), Sender: "1@lid", Timestamp: t0.Add(time.Duration(i) * time.Minute),
			Kind: "image", Text: txt, AlbumParent: "ALB", Raw: []byte{1, 2}}
		if err := s.SaveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// seen again (history sync) after an edit: the edit wins, the row isn't duplicated
	if err := s.EditMessage(ctx, "1", chat, "A", "edited caption"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveMessage(ctx, &core.Message{Account: "1", ChatJID: chat, ID: "A", Timestamp: t0, Kind: "image", Text: "photo caption"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMediaPath(ctx, "1", chat, "B", "123@g.us/B.jpg"); err != nil {
		t.Fatal(err)
	}

	chats, err := s.ListChats(ctx, core.ChatQuery{Search: "wor", Limit: 10})
	if err != nil || len(chats) != 1 || chats[0].Name != "Work" || chats[0].LastMessageAt == nil || !chats[0].LastMessageAt.Equal(t0) {
		t.Fatalf("chats = %+v, %v", chats, err)
	}
	after := t0.Add(30 * time.Second)
	msgs, err := s.ListMessages(ctx, core.MessageQuery{Chat: chat, After: &after})
	if err != nil || len(msgs) != 2 || msgs[0].ID != "B" || msgs[1].Text != "price 335" {
		t.Fatalf("after: %+v, %v", msgs, err)
	}
	msgs, err = s.ListMessages(ctx, core.MessageQuery{Chat: chat, Search: "EDITED", Newest: true})
	if err != nil || len(msgs) != 1 || msgs[0].Text != "edited caption" || !msgs[0].Edited || !msgs[0].Timestamp.Equal(t0) {
		t.Fatalf("search: %+v, %v", msgs, err)
	}
	m, err := s.GetMessage(ctx, "", "", "B")
	if err != nil || m == nil || m.MediaPath != "123@g.us/B.jpg" || m.AlbumParent != "ALB" || len(m.Raw) != 2 {
		t.Fatalf("get: %+v, %v", m, err)
	}
	if err := s.DeleteMessage(ctx, "1", chat, "C"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.GetMessage(ctx, "1", chat, "C"); m == nil || !m.Deleted {
		t.Fatalf("deleted: %+v", m)
	}

	// A second account in the same group keeps its own copy; filters keep them apart.
	if err := s.SaveMessage(ctx, &core.Message{Account: "2", ChatJID: chat, ID: "A", Timestamp: t0, Kind: "text", Text: "photo caption"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertChat(ctx, "2", chat, "Work (2)", true, t0); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "2"}); len(msgs) != 1 || msgs[0].Account != "2" || msgs[0].Edited {
		t.Fatalf("account 2: %+v", msgs)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "1"}); len(msgs) != 3 {
		t.Fatalf("account 1: %d messages", len(msgs))
	}
	if chats, _ := s.ListChats(ctx, core.ChatQuery{Limit: 10}); len(chats) != 2 {
		t.Fatalf("both accounts' chats: %+v", chats)
	}
	if chats, _ := s.ListChats(ctx, core.ChatQuery{Account: "2", Limit: 10}); len(chats) != 1 || chats[0].Name != "Work (2)" {
		t.Fatalf("account 2 chats: %+v", chats)
	}
	if s.ChatName(ctx, "1", chat) != "Work" {
		t.Fatal("chat names mixed up between accounts")
	}
}

// Databases made before several accounts were supported get the account column, filled with the linked account.
func TestMigrateAccountsSQLite(t *testing.T) {
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testMigrate(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func TestMigrateAccountsPostgres(t *testing.T) {
	db, dialect, err := OpenDatabase(storetest.PostgresURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testMigrate(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

// schemaV2 is the schema with accounts, before networks and Telegram (version 2).
func schemaV2(sqlite bool) string {
	s := schemaPostgres
	if sqlite {
		s = schemaSQLite
	}
	s = s[:strings.Index(s, "CREATE TABLE IF NOT EXISTS tg_sessions")]
	return strings.NewReplacer(
		"	network         text NOT NULL DEFAULT 'whatsapp',\n", "", "	network         TEXT NOT NULL DEFAULT 'whatsapp',\n", "",
		"	network      text NOT NULL DEFAULT 'whatsapp',\n", "", "	network      TEXT NOT NULL DEFAULT 'whatsapp',\n", "").Replace(s)
}

// oldSchema is the schema before accounts (version 1).
func oldSchema(sqlite bool) string {
	s := schemaV2(sqlite)
	s = strings.NewReplacer(
		"	account         text NOT NULL DEFAULT '',\n", "", "	account         TEXT NOT NULL DEFAULT '',\n", "",
		"	account      text NOT NULL DEFAULT '',\n", "", "	account      TEXT NOT NULL DEFAULT '',\n", "",
		"PRIMARY KEY (account, jid)", "PRIMARY KEY (jid)", "PRIMARY KEY (account, chat_jid, id)", "PRIMARY KEY (chat_jid, id)",
		"(account, chat_jid, ts)", "(chat_jid, ts)").Replace(s)
	return s
}

func testMigrate(t *testing.T, s *Store) {
	ctx := context.Background()
	for _, stmt := range strings.Split(oldSchema(s.sqlite), ";") {
		if strings.TrimSpace(stmt) == "" || strings.Contains(stmt, "INDEX") {
			continue
		}
		if strings.Contains(stmt, "account") || strings.Contains(stmt, "network") {
			t.Fatalf("old schema still mentions account or network: %s", stmt)
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	ts := any(time.Now())
	if s.sqlite {
		ts = time.Now().UnixMilli()
	}
	if _, err := s.db.ExecContext(ctx, s.q(`INSERT INTO wa_chats (jid, name, is_group) VALUES ('g@g.us', 'Group', true)`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.q(`INSERT INTO wa_messages (chat_jid, id, ts, kind, text) VALUES ('g@g.us', 'X', $1, 'text', 'hello')`), ts); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx, "201000000001"); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx, "201000000001"); err != nil { // running again changes nothing
		t.Fatal(err)
	}
	msgs, err := s.ListMessages(ctx, core.MessageQuery{Account: "201000000001"})
	if err != nil || len(msgs) != 1 || msgs[0].Text != "hello" || msgs[0].Network != core.WhatsApp {
		t.Fatalf("migrated messages: %+v %v", msgs, err)
	}
	chats, _ := s.ListChats(ctx, core.ChatQuery{Account: "201000000001", Limit: 10})
	if len(chats) != 1 || chats[0].Name != "Group" || chats[0].Network != core.WhatsApp {
		t.Fatalf("migrated chats: %+v", chats)
	}
	// The same message can now be stored for a second account.
	if err := s.SaveMessage(ctx, &core.Message{Account: "201000000002", ChatJID: "g@g.us", ID: "X", Timestamp: time.Now(), Kind: "text"}); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{}); len(msgs) != 2 {
		t.Fatalf("want one copy per account, got %d", len(msgs))
	}
}

// Rows an older version stored while nothing was linked go to the first account that links.
func TestAdoptOrphans(t *testing.T) {
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{db: db, sqlite: dialect == "sqlite3"}
	ctx := context.Background()
	if err := s.Init(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, acct := range []string{"", ""} {
		_ = s.SaveMessage(ctx, &core.Message{Account: acct, ChatJID: "c", ID: "1", Timestamp: time.Now(), Kind: "text"})
	}
	_ = s.SaveMessage(ctx, &core.Message{Account: "", ChatJID: "c", ID: "2", Timestamp: time.Now(), Kind: "text"})
	_ = s.SaveMessage(ctx, &core.Message{Account: "9", ChatJID: "c", ID: "2", Timestamp: time.Now(), Kind: "text"}) // already has it
	if err := s.AdoptOrphans(ctx, "9"); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "9"}); len(msgs) != 2 {
		t.Fatalf("adopted: %+v", msgs)
	}
}

// Databases with accounts but no networks (version 2, before Telegram) get the network column: all WhatsApp.
func TestMigrateNetworkSQLite(t *testing.T) {
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testMigrateNetwork(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func TestMigrateNetworkPostgres(t *testing.T) {
	db, dialect, err := OpenDatabase(storetest.PostgresURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testMigrateNetwork(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func testMigrateNetwork(t *testing.T, s *Store) {
	ctx := context.Background()
	for _, stmt := range strings.Split(schemaV2(s.sqlite), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if strings.Contains(stmt, "network") || strings.Contains(stmt, "tg_") {
			t.Fatalf("version 2 schema mentions networks: %s", stmt)
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	ts := any(time.Now())
	if s.sqlite {
		ts = time.Now().UnixMilli()
	}
	if _, err := s.db.ExecContext(ctx, s.q(`INSERT INTO wa_chats (account, jid, name) VALUES ('201000000001', 'g@g.us', 'Group')`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.q(`INSERT INTO wa_messages (account, chat_jid, id, ts, kind) VALUES ('201000000001', 'g@g.us', 'X', $1, 'text')`), ts); err != nil {
		t.Fatal(err)
	}
	for range 2 { // running again changes nothing
		if err := s.Init(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Network: core.WhatsApp}); len(msgs) != 1 || msgs[0].Network != core.WhatsApp {
		t.Fatalf("migrated messages: %+v", msgs)
	}
	if chats, _ := s.ListChats(ctx, core.ChatQuery{Network: core.WhatsApp}); len(chats) != 1 {
		t.Fatalf("migrated chats: %+v", chats)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Network: core.Telegram}); len(msgs) != 0 {
		t.Fatalf("telegram filter: %+v", msgs)
	}
}

// Telegram rows are tagged telegram, and the tg_* tables keep sessions and sync state per account.
func TestTelegramStore(t *testing.T) {
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "tg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testTelegramStore(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func TestTelegramStorePostgres(t *testing.T) {
	db, dialect, err := OpenDatabase(storetest.PostgresURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testTelegramStore(t, &Store{db: db, sqlite: dialect == "sqlite3"})
}

func testTelegramStore(t *testing.T, s *Store) {
	ctx := context.Background()
	if err := s.Init(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// The same phone number on both networks: two accounts, kept apart.
	_ = s.UpsertChat(ctx, "201000000001", "g@g.us", "WA group", true, time.Now())
	_ = s.UpsertChat(ctx, "tg:201000000001", "tg:-100789", "TG group", true, time.Now())
	_ = s.SaveMessage(ctx, &core.Message{Account: "tg:201000000001", ChatJID: "tg:-100789", ID: "5", Timestamp: time.Now(), Kind: "text"})
	if chats, _ := s.ListChats(ctx, core.ChatQuery{Network: core.Telegram}); len(chats) != 1 || chats[0].Name != "TG group" || chats[0].Network != core.Telegram {
		t.Fatalf("telegram chats: %+v", chats)
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "tg:201000000001"}); len(msgs) != 1 || msgs[0].Network != core.Telegram {
		t.Fatalf("telegram messages: %+v", msgs)
	}

	if d, err := s.TGSession(ctx, "tg:new"); err != nil || d != nil {
		t.Fatalf("no session yet: %v %v", d, err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SetTGSession(ctx, "tg:new", []byte("one")))
	must(s.SetTGSession(ctx, "tg:new", []byte("two")))
	must(s.SetTGState(ctx, "tg:new", TGState{Pts: 10, Qts: 1, Date: 1700000000, Seq: 3}))
	must(s.SetTGStateField(ctx, "tg:new", "pts", 11))
	if s.SetTGStateField(ctx, "tg:new", "pts = 0; --", 1) == nil {
		t.Fatal("unknown state field accepted")
	}
	must(s.SetTGChannelPts(ctx, "tg:new", 789, 40))
	must(s.SetTGChannelPts(ctx, "tg:new", 789, 41))
	must(s.SetTGAccessHash(ctx, "tg:new", -100789, -42))
	must(s.SetTGSession(ctx, "tg:201000000002", []byte("stale")))
	must(s.RenameTGAccount(ctx, "tg:new", "tg:201000000002"))

	if d, _ := s.TGSession(ctx, "tg:201000000002"); string(d) != "two" {
		t.Fatalf("renamed session: %q", d)
	}
	if st, ok, _ := s.TGState(ctx, "tg:201000000002"); !ok || st != (TGState{Pts: 11, Qts: 1, Date: 1700000000, Seq: 3}) {
		t.Fatalf("state: %+v %v", st, ok)
	}
	if ch, _ := s.TGChannels(ctx, "tg:201000000002"); len(ch) != 1 || ch[789] != 41 {
		t.Fatalf("channels: %v", ch)
	}
	if h, ok, _ := s.TGAccessHash(ctx, "tg:201000000002", -100789); !ok || h != -42 {
		t.Fatalf("access hash: %d %v", h, ok)
	}
	if list, _ := s.TGAccounts(ctx); len(list) != 1 || list[0] != "tg:201000000002" {
		t.Fatalf("accounts: %v", list)
	}
	must(s.DeleteTGAccount(ctx, "tg:201000000002"))
	if list, _ := s.TGAccounts(ctx); len(list) != 0 {
		t.Fatalf("after delete: %v", list)
	}
	if _, ok, _ := s.TGState(ctx, "tg:201000000002"); ok {
		t.Fatal("state kept after delete")
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "tg:201000000002"}); len(msgs) != 0 {
		t.Fatal("unexpected messages")
	}
	if msgs, _ := s.ListMessages(ctx, core.MessageQuery{Account: "tg:201000000001"}); len(msgs) != 1 {
		t.Fatal("messages must survive forgetting a session")
	}
}

func TestDatabaseURL(t *testing.T) {
	if _, _, err := OpenDatabase("host=localhost user=wa dbname=x"); err == nil {
		t.Error("keyword connection string accepted as a SQLite path")
	}
}

func TestSearchAndInitOnBothDatabases(t *testing.T) {
	for name, url := range map[string]func(testing.TB) string{"sqlite": storetest.SQLiteURL, "postgres": storetest.PostgresURL} {
		t.Run(name, func(t *testing.T) {
			db, dialect, err := OpenDatabase(url(t))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s, ctx := New(db, dialect), context.Background()
			for i := 0; i < 2; i++ { // a second Init changes nothing
				if err := s.Init(ctx, ""); err != nil {
					t.Fatalf("Init %d: %v", i+1, err)
				}
			}
			t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
			for i, text := range []string{"الشحنة وصلت امبارح", "Delivery on TUESDAY", "no match here"} {
				m := &core.Message{Account: "1", Network: core.WhatsApp, ChatJID: "c@s.whatsapp.net", ID: fmt.Sprint(i),
					Timestamp: t0.Add(time.Duration(i) * time.Minute), Kind: "text", Text: text}
				if err := s.SaveMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SetTranscript(ctx, "1", "c@s.whatsapp.net", "2", "voice: الفاتورة"); err != nil {
				t.Fatal(err)
			}
			for q, want := range map[string]string{"الشحنة": "0", "tuesday": "1", "الفاتورة": "2"} {
				ms, err := s.ListMessages(ctx, core.MessageQuery{Search: q})
				if err != nil || len(ms) != 1 || ms[0].ID != want {
					t.Errorf("search %q: %d messages %v, want message %s", q, len(ms), err, want)
				}
			}
			if v, err := s.GetState(ctx, "never set"); v != "" || err != nil {
				t.Errorf("GetState of a missing key: %q, %v", v, err)
			}
		})
	}
}

// A database error while checking what to upgrade must stop Init, not look like a new database.
func TestInitReportsDatabaseErrors(t *testing.T) {
	db, dialect, err := OpenDatabase(storetest.SQLiteURL(t))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := New(db, dialect).Init(context.Background(), ""); err == nil {
		t.Fatal("Init on a closed database succeeded")
	}
	if _, err := New(db, dialect).GetState(context.Background(), "k"); err == nil {
		t.Fatal("GetState on a closed database returned no error")
	}
}

func TestGetChatAndEachMessage(t *testing.T) {
	for name, url := range map[string]func(testing.TB) string{"sqlite": storetest.SQLiteURL, "postgres": storetest.PostgresURL} {
		t.Run(name, func(t *testing.T) {
			db, dialect, err := OpenDatabase(url(t))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s, ctx := New(db, dialect), context.Background()
			if err := s.Init(ctx, ""); err != nil {
				t.Fatal(err)
			}
			t0 := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
			group := "120363000000000000@g.us"
			for _, acct := range []string{"1", "2"} { // a group both accounts are in
				if err := s.UpsertChat(ctx, acct, group, "Family", true, t0); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 5 {
				m := &core.Message{Account: "1", Network: core.WhatsApp, ChatJID: group, ID: fmt.Sprint("M", 4-i),
					Timestamp: t0.Add(-time.Duration(i) * time.Hour), Kind: "text"}
				if err := s.SaveMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
			}

			if c, err := s.GetChat(ctx, "2", group); err != nil || c == nil || c.Account != "2" || c.Name != "Family" || !c.IsGroup {
				t.Errorf("GetChat with its account: %+v, %v", c, err)
			}
			if _, err := s.GetChat(ctx, "", group); !errors.Is(err, core.ErrAmbiguous) {
				t.Errorf("GetChat of a shared chat without its account: %v", err)
			}
			if c, err := s.GetChat(ctx, "", "nobody@s.whatsapp.net"); c != nil || err != nil {
				t.Errorf("GetChat of no chat: %+v, %v", c, err)
			}

			var ids []string
			if err := s.EachMessage(ctx, "1", group, func(m core.Message) error { ids = append(ids, m.ID); return nil }); err != nil {
				t.Fatal(err)
			}
			if strings.Join(ids, ",") != "M0,M1,M2,M3,M4" {
				t.Errorf("EachMessage order: %v", ids)
			}
			stop := errors.New("stop")
			n := 0
			if err := s.EachMessage(ctx, "1", group, func(core.Message) error { n++; return stop }); err != stop || n != 1 {
				t.Errorf("EachMessage didn't stop at the first error: %v after %d", err, n)
			}
			if m, err := s.OldestMessage(ctx, "1", group); err != nil || m == nil || m.ID != "M0" {
				t.Errorf("OldestMessage: %+v, %v", m, err)
			}
			if m, err := s.OldestMessage(ctx, "2", group); err != nil || m != nil {
				t.Errorf("OldestMessage of an empty chat: %+v, %v", m, err)
			}
		})
	}
}
