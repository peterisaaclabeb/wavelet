package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // driver "pgx" (PostgreSQL)
	_ "modernc.org/sqlite"             // driver "sqlite" (pure Go, no cgo)
)

// Store keeps chats and messages. Two backends: PostgreSQL and SQLite (a single file, no server needed).
// WhatsApp's own keys and sessions live in the whatsmeow_* tables of the same database (see main.go).
type Store struct {
	db     *sql.DB
	sqlite bool
}

// OpenDatabase opens DATABASE_URL:
//
//	postgres://user:pass@host:5432/db  (or postgresql://)  → PostgreSQL
//	sqlite:///data/wavelet.db, file:/data/wavelet.db, or a plain path → SQLite
//	empty                                                  → SQLite at /data/wavelet.db
//
// It returns the database and the whatsmeow dialect name ("postgres" or "sqlite3").
func OpenDatabase(url string) (*sql.DB, string, error) {
	if strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://") {
		db, err := sql.Open("pgx", url)
		return db, "postgres", err
	}
	if strings.Contains(url, "=") && !strings.HasPrefix(url, "sqlite://") && !strings.HasPrefix(url, "file:") {
		return nil, "", fmt.Errorf("DATABASE_URL must be a postgres:// URL, sqlite:///path, or empty (got a keyword string)")
	}
	path := strings.TrimPrefix(strings.TrimPrefix(url, "sqlite://"), "file:")
	if path == "" {
		path = "/data/wavelet.db"
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, "", err
	}
	// WAL lets readers work while a message is being written; foreign keys are required by whatsmeow.
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, "", err
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; one connection avoids "database is locked"
	return db, "sqlite3", nil
}

const schemaPostgres = `
CREATE TABLE IF NOT EXISTS wa_chats (
	account         text NOT NULL DEFAULT '',
	network         text NOT NULL DEFAULT 'whatsapp',
	jid             text NOT NULL,
	name            text NOT NULL DEFAULT '',
	is_group        boolean NOT NULL DEFAULT false,
	last_message_at timestamptz,
	PRIMARY KEY (account, jid)
);
CREATE TABLE IF NOT EXISTS wa_messages (
	account      text NOT NULL DEFAULT '',
	network      text NOT NULL DEFAULT 'whatsapp',
	chat_jid     text NOT NULL,
	id           text NOT NULL,
	sender       text NOT NULL DEFAULT '',
	sender_name  text NOT NULL DEFAULT '',
	from_me      boolean NOT NULL DEFAULT false,
	ts           timestamptz NOT NULL,
	kind         text NOT NULL,
	text         text NOT NULL DEFAULT '',
	media_type   text NOT NULL DEFAULT '',
	mimetype     text NOT NULL DEFAULT '',
	file_name    text NOT NULL DEFAULT '',
	file_length  bigint NOT NULL DEFAULT 0,
	album_parent text NOT NULL DEFAULT '',
	quoted_id    text NOT NULL DEFAULT '',
	forwarded    boolean NOT NULL DEFAULT false,
	edited       boolean NOT NULL DEFAULT false,
	deleted      boolean NOT NULL DEFAULT false,
	media_path   text NOT NULL DEFAULT '',
	transcript   text NOT NULL DEFAULT '',
	raw          bytea,
	PRIMARY KEY (account, chat_jid, id)
);
CREATE INDEX IF NOT EXISTS wa_messages_account_chat_ts ON wa_messages (account, chat_jid, ts);
CREATE INDEX IF NOT EXISTS wa_messages_chat_ts2 ON wa_messages (chat_jid, ts);
CREATE INDEX IF NOT EXISTS wa_messages_id ON wa_messages (id);
CREATE INDEX IF NOT EXISTS wa_messages_ts ON wa_messages (ts);
CREATE TABLE IF NOT EXISTS wa_state (
	key   text PRIMARY KEY,
	value text NOT NULL
);
CREATE TABLE IF NOT EXISTS tg_sessions (
	account text PRIMARY KEY,
	data    bytea NOT NULL
);
CREATE TABLE IF NOT EXISTS tg_state (
	account text PRIMARY KEY,
	pts     bigint NOT NULL DEFAULT 0,
	qts     bigint NOT NULL DEFAULT 0,
	date    bigint NOT NULL DEFAULT 0,
	seq     bigint NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS tg_channel_state (
	account text NOT NULL,
	channel bigint NOT NULL,
	pts     bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (account, channel)
);
CREATE TABLE IF NOT EXISTS tg_peers (
	account     text NOT NULL,
	peer        bigint NOT NULL,
	access_hash bigint NOT NULL,
	PRIMARY KEY (account, peer)
);
`

// SQLite: times are stored as Unix milliseconds (INTEGER) so they sort and compare correctly.
const schemaSQLite = `
CREATE TABLE IF NOT EXISTS wa_chats (
	account         TEXT NOT NULL DEFAULT '',
	network         TEXT NOT NULL DEFAULT 'whatsapp',
	jid             TEXT NOT NULL,
	name            TEXT NOT NULL DEFAULT '',
	is_group        INTEGER NOT NULL DEFAULT 0,
	last_message_at INTEGER,
	PRIMARY KEY (account, jid)
);
CREATE TABLE IF NOT EXISTS wa_messages (
	account      TEXT NOT NULL DEFAULT '',
	network      TEXT NOT NULL DEFAULT 'whatsapp',
	chat_jid     TEXT NOT NULL,
	id           TEXT NOT NULL,
	sender       TEXT NOT NULL DEFAULT '',
	sender_name  TEXT NOT NULL DEFAULT '',
	from_me      INTEGER NOT NULL DEFAULT 0,
	ts           INTEGER NOT NULL,
	kind         TEXT NOT NULL,
	text         TEXT NOT NULL DEFAULT '',
	media_type   TEXT NOT NULL DEFAULT '',
	mimetype     TEXT NOT NULL DEFAULT '',
	file_name    TEXT NOT NULL DEFAULT '',
	file_length  INTEGER NOT NULL DEFAULT 0,
	album_parent TEXT NOT NULL DEFAULT '',
	quoted_id    TEXT NOT NULL DEFAULT '',
	forwarded    INTEGER NOT NULL DEFAULT 0,
	edited       INTEGER NOT NULL DEFAULT 0,
	deleted      INTEGER NOT NULL DEFAULT 0,
	media_path   TEXT NOT NULL DEFAULT '',
	transcript   TEXT NOT NULL DEFAULT '',
	raw          BLOB,
	PRIMARY KEY (account, chat_jid, id)
);
CREATE INDEX IF NOT EXISTS wa_messages_account_chat_ts ON wa_messages (account, chat_jid, ts);
CREATE INDEX IF NOT EXISTS wa_messages_chat_ts2 ON wa_messages (chat_jid, ts);
CREATE INDEX IF NOT EXISTS wa_messages_id ON wa_messages (id);
CREATE INDEX IF NOT EXISTS wa_messages_ts ON wa_messages (ts);
CREATE TABLE IF NOT EXISTS wa_state (
	key   text PRIMARY KEY,
	value text NOT NULL
);
CREATE TABLE IF NOT EXISTS tg_sessions (
	account TEXT PRIMARY KEY,
	data    BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS tg_state (
	account TEXT PRIMARY KEY,
	pts     INTEGER NOT NULL DEFAULT 0,
	qts     INTEGER NOT NULL DEFAULT 0,
	date    INTEGER NOT NULL DEFAULT 0,
	seq     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS tg_channel_state (
	account TEXT NOT NULL,
	channel INTEGER NOT NULL,
	pts     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account, channel)
);
CREATE TABLE IF NOT EXISTS tg_peers (
	account     TEXT NOT NULL,
	peer        INTEGER NOT NULL,
	access_hash INTEGER NOT NULL,
	PRIMARY KEY (account, peer)
);
`

// GetState and SetState keep small settings that must survive restarts.
func (s *Store) GetState(ctx context.Context, key string) string {
	var v string
	_ = s.db.QueryRowContext(ctx, s.q(`SELECT value FROM wa_state WHERE key = $1`), key).Scan(&v)
	return v
}

func (s *Store) SetState(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO wa_state (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`), key, value)
	return err
}

// Init creates the tables, or brings an older database up to date. Databases from before several accounts were
// supported have no account column: their chats and messages are given to legacyAccount (the account that was
// linked then; empty when none was, and AdoptOrphans gives them to the next one that links).
func (s *Store) Init(ctx context.Context, legacyAccount string) error {
	if err := s.migrateAccounts(ctx, legacyAccount); err != nil {
		return fmt.Errorf("adding accounts to the tables: %w", err)
	}
	if err := s.migrateNetwork(ctx); err != nil {
		return fmt.Errorf("adding networks to the tables: %w", err)
	}
	if s.hasColumn(ctx, "wa_messages", "account") && !s.hasColumn(ctx, "wa_messages", "transcript") {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE wa_messages ADD COLUMN transcript text NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("adding transcripts to the messages table: %w", err)
		}
	}
	schema := schemaPostgres
	if s.sqlite {
		schema = schemaSQLite
	}
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migrateAccounts adds the account column to tables made by older versions and makes it part of their keys
// (the same group can then be stored once per account). It does nothing on new or already updated databases.
func (s *Store) migrateAccounts(ctx context.Context, legacyAccount string) error {
	has := func(table, column string) bool { return s.hasColumn(ctx, table, column) }
	if !has("wa_messages", "chat_jid") || has("wa_messages", "account") {
		return nil // a new database, or already done
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var steps []string
	if s.sqlite { // SQLite can't change a primary key: copy into new tables
		for _, t := range []struct{ name, schema string }{{"wa_chats", schemaSQLite}, {"wa_messages", schemaSQLite}} {
			start := strings.Index(t.schema, "CREATE TABLE IF NOT EXISTS "+t.name+" (")
			create := t.schema[start : start+strings.Index(t.schema[start:], ";")]
			create = strings.Replace(create, "IF NOT EXISTS "+t.name+" ", t.name+"_new ", 1)
			cols := "jid, name, is_group, last_message_at"
			if t.name == "wa_messages" {
				cols = strings.Join(strings.Fields(strings.ReplaceAll(msgCols, ",", " ")), ", ")
			}
			steps = append(steps, create,
				`INSERT INTO `+t.name+`_new (account, `+cols+`) SELECT $1, `+cols+` FROM `+t.name,
				`DROP TABLE `+t.name, `ALTER TABLE `+t.name+`_new RENAME TO `+t.name)
		}
	} else {
		steps = []string{
			`ALTER TABLE wa_chats ADD COLUMN account text NOT NULL DEFAULT ''`,
			`ALTER TABLE wa_messages ADD COLUMN account text NOT NULL DEFAULT ''`,
			`UPDATE wa_chats SET account = $1`,
			`UPDATE wa_messages SET account = $1`,
			`ALTER TABLE wa_chats DROP CONSTRAINT wa_chats_pkey, ADD PRIMARY KEY (account, jid)`,
			`ALTER TABLE wa_messages DROP CONSTRAINT wa_messages_pkey, ADD PRIMARY KEY (account, chat_jid, id)`,
			`DROP INDEX IF EXISTS wa_messages_chat_ts`,
		}
	}
	for _, st := range steps {
		var args []any
		if strings.Contains(st, "$1") {
			args = []any{legacyAccount}
		}
		if _, err := tx.ExecContext(ctx, s.q(st), args...); err != nil {
			return fmt.Errorf("%s: %w", strings.Fields(st)[0]+" "+strings.Fields(st)[1]+" "+strings.Fields(st)[2], err)
		}
	}
	return tx.Commit()
}

func (s *Store) hasColumn(ctx context.Context, table, column string) bool {
	var n int
	q := `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`
	if s.sqlite {
		q = `SELECT COUNT(*) FROM pragma_table_info($1) WHERE name = $2`
	}
	_ = s.db.QueryRowContext(ctx, s.q(q), table, column).Scan(&n)
	return n > 0
}

// migrateNetwork adds the network column (everything stored before Telegram is WhatsApp).
func (s *Store) migrateNetwork(ctx context.Context) error {
	for _, table := range []string{"wa_chats", "wa_messages"} {
		if !s.hasColumn(ctx, table, "account") || s.hasColumn(ctx, table, "network") {
			continue // a new database, or already done
		}
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN network text NOT NULL DEFAULT 'whatsapp'`); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	return nil
}

// AdoptOrphans gives chats and messages stored without an account (by an older version, while nothing was linked)
// to account. Rows the account already has are left alone.
func (s *Store) AdoptOrphans(ctx context.Context, account string) error {
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_chats SET account = $1 WHERE account = ''
		AND NOT EXISTS (SELECT 1 FROM wa_chats c WHERE c.account = $1 AND c.jid = wa_chats.jid)`), account)
	if err == nil {
		_, err = s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET account = $1 WHERE account = ''
			AND NOT EXISTS (SELECT 1 FROM wa_messages m WHERE m.account = $1 AND m.chat_jid = wa_messages.chat_jid AND m.id = wa_messages.id)`), account)
	}
	return err
}

var placeholder = regexp.MustCompile(`\$(\d+)`)

// q adapts a PostgreSQL query for SQLite: $1 → ?1, ILIKE → LIKE, GREATEST → MAX, no casts.
func (s *Store) q(query string) string {
	if !s.sqlite {
		return query
	}
	query = placeholder.ReplaceAllString(query, "?$1")
	r := strings.NewReplacer("ILIKE", "LIKE", "GREATEST(", "MAX(", "::timestamptz", "")
	return r.Replace(query)
}

// t converts a time for the database (SQLite keeps Unix milliseconds).
func (s *Store) t(t time.Time) any {
	if s.sqlite {
		return t.UnixMilli()
	}
	return t
}

func (s *Store) tp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return s.t(*t)
}

// timeScanner reads a time column from either backend.
type timeScanner struct {
	t     *time.Time
	valid bool
}

func (ts *timeScanner) Scan(v any) error {
	switch x := v.(type) {
	case nil:
		ts.valid = false
		return nil
	case time.Time:
		*ts.t, ts.valid = x, true
	case int64:
		*ts.t, ts.valid = time.UnixMilli(x), true
	default:
		return fmt.Errorf("unexpected time value %T", v)
	}
	return nil
}

type Chat struct {
	Account       string     `json:"account"`
	Network       string     `json:"network"`
	JID           string     `json:"jid"`
	Name          string     `json:"name"`
	IsGroup       bool       `json:"is_group"`
	LastMessageAt *time.Time `json:"last_message_at,omitempty"`
}

type Message struct {
	Account     string    `json:"account"`
	Network     string    `json:"network"`
	ChatJID     string    `json:"chat_jid"`
	ID          string    `json:"id"`
	Sender      string    `json:"sender"`
	SenderName  string    `json:"sender_name,omitempty"`
	FromMe      bool      `json:"from_me"`
	Timestamp   time.Time `json:"timestamp"`
	Kind        string    `json:"kind"`
	Text        string    `json:"text,omitempty"`
	MediaType   string    `json:"media_type,omitempty"`
	Mimetype    string    `json:"mimetype,omitempty"`
	FileName    string    `json:"file_name,omitempty"`
	FileLength  int64     `json:"file_length,omitempty"`
	AlbumParent string    `json:"album_parent,omitempty"`
	QuotedID    string    `json:"quoted_id,omitempty"`
	Forwarded   bool      `json:"forwarded,omitempty"`
	Edited      bool      `json:"edited,omitempty"`
	Deleted     bool      `json:"deleted,omitempty"`
	MediaPath   string    `json:"media_path,omitempty"`
	Transcript  string    `json:"transcript,omitempty"` // a voice note's text (see transcribe.go)
	Raw         []byte    `json:"-"`
}

// UpsertChat records a chat. An empty name never overwrites a known one; a zero time doesn't move last_message_at.
func (s *Store) UpsertChat(ctx context.Context, account, jid, name string, isGroup bool, at time.Time) error {
	var atArg any
	if !at.IsZero() {
		atArg = s.t(at)
	}
	_, err := s.db.ExecContext(ctx, s.q(`
		INSERT INTO wa_chats (account, jid, name, is_group, last_message_at, network) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (account, jid) DO UPDATE SET
			name = CASE WHEN EXCLUDED.name <> '' THEN EXCLUDED.name ELSE wa_chats.name END,
			is_group = EXCLUDED.is_group,
			last_message_at = GREATEST(COALESCE(wa_chats.last_message_at, EXCLUDED.last_message_at),
			                           COALESCE(EXCLUDED.last_message_at, wa_chats.last_message_at))`),
		account, jid, name, isGroup, atArg, networkOf(account))
	return err
}

func (s *Store) ChatName(ctx context.Context, account, jid string) string {
	var name string
	_ = s.db.QueryRowContext(ctx, s.q(`SELECT name FROM wa_chats WHERE account = $1 AND jid = $2`), account, jid).Scan(&name)
	return name
}

// SaveMessage inserts a message, or refreshes it when seen again (history sync), keeping a downloaded file and edits.
func (s *Store) SaveMessage(ctx context.Context, m *Message) error {
	_, err := s.db.ExecContext(ctx, s.q(`
		INSERT INTO wa_messages (chat_jid, id, sender, sender_name, from_me, ts, kind, text, media_type, mimetype,
			file_name, file_length, album_parent, quoted_id, forwarded, raw, account, network)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		ON CONFLICT (account, chat_jid, id) DO UPDATE SET
			sender = EXCLUDED.sender,
			sender_name = CASE WHEN EXCLUDED.sender_name <> '' THEN EXCLUDED.sender_name ELSE wa_messages.sender_name END,
			kind = EXCLUDED.kind,
			text = CASE WHEN wa_messages.edited THEN wa_messages.text ELSE EXCLUDED.text END,
			media_type = EXCLUDED.media_type, mimetype = EXCLUDED.mimetype, file_name = EXCLUDED.file_name,
			file_length = EXCLUDED.file_length, album_parent = EXCLUDED.album_parent, quoted_id = EXCLUDED.quoted_id,
			forwarded = EXCLUDED.forwarded, raw = EXCLUDED.raw`),
		m.ChatJID, m.ID, m.Sender, m.SenderName, m.FromMe, s.t(m.Timestamp), m.Kind, m.Text, m.MediaType, m.Mimetype,
		m.FileName, m.FileLength, m.AlbumParent, m.QuotedID, m.Forwarded, m.Raw, m.Account, networkOf(m.Account))
	return err
}

func (s *Store) EditMessage(ctx context.Context, account, chat, id, text string) error {
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET text = $4, edited = true WHERE account = $1 AND chat_jid = $2 AND id = $3`), account, chat, id, text)
	return err
}

func (s *Store) DeleteMessage(ctx context.Context, account, chat, id string) error {
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET deleted = true WHERE account = $1 AND chat_jid = $2 AND id = $3`), account, chat, id)
	return err
}

// SetTranscript records a voice note's text, on every copy of the message (see sameMessage).
func (s *Store) SetTranscript(ctx context.Context, account, chat, id, text string) error {
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET transcript = $4 WHERE `+sameMessage), account, chat, id, text)
	return err
}

// sameMessage matches every stored copy of message ($1 account, $2 chat, $3 id). A WhatsApp message ID is unique,
// so a group message seen by several accounts is one message with one file. Telegram numbers the messages of
// private chats and basic groups per account, so there only the account's own copy is the same message.
const sameMessage = `chat_jid = $2 AND id = $3 AND (network = 'whatsapp' OR account = $1)`

// SetMediaPath records a downloaded file, on every copy of the message (see sameMessage).
func (s *Store) SetMediaPath(ctx context.Context, account, chat, id, path string) error {
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET media_path = $4 WHERE `+sameMessage), account, chat, id, path)
	return err
}

// msgCols are the columns scanMessages reads (selectCols adds account and network at the end).
const msgCols = `chat_jid, id, sender, sender_name, from_me, ts, kind, text, media_type, mimetype, file_name,
	file_length, album_parent, quoted_id, forwarded, edited, deleted, media_path, raw`

const selectCols = msgCols + `, account, network, transcript`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.Sender, &m.SenderName, &m.FromMe, &timeScanner{t: &m.Timestamp},
			&m.Kind, &m.Text, &m.MediaType, &m.Mimetype, &m.FileName, &m.FileLength, &m.AlbumParent, &m.QuotedID,
			&m.Forwarded, &m.Edited, &m.Deleted, &m.MediaPath, &m.Raw, &m.Account, &m.Network, &m.Transcript); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// errAmbiguous: an ID given without enough of its chat and account matches different messages.
var errAmbiguous = errors.New("several messages have this ID: say which chat (and, for Telegram, which account)")

// GetMessage finds a message by id; chat and account narrow it down when given ("" = any). Copies of one WhatsApp
// message in several accounts are the same message (a copy with downloaded media comes first); anything else that
// matches more than one message is errAmbiguous, so a caller never gets another chat's message by mistake.
func (s *Store) GetMessage(ctx context.Context, account, chat, id string) (*Message, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT `+selectCols+` FROM wa_messages
		WHERE id = $1 AND ($2 = '' OR chat_jid = $2) AND ($3 = '' OR account = $3)
		ORDER BY CASE WHEN media_path <> '' THEN 0 ELSE 1 END, account LIMIT 50`), id, chat, account)
	if err != nil {
		return nil, err
	}
	ms, err := scanMessages(rows)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	for _, m := range ms[1:] {
		if m.ChatJID != ms[0].ChatJID || m.Network != ms[0].Network || m.Network != netWhatsApp {
			return nil, errAmbiguous
		}
	}
	return &ms[0], nil
}

type MessageQuery struct {
	Account string // "" = all accounts
	Network string // "" = all networks
	Chat    string
	After   *time.Time
	Before  *time.Time
	Search  string
	Limit   int
	Newest  bool // newest first (default: oldest first)
}

func (s *Store) ListMessages(ctx context.Context, q MessageQuery) ([]Message, error) {
	if q.Limit <= 0 {
		q.Limit = 100
	}
	q.Limit = min(q.Limit, 1000)
	order := "ASC"
	if q.Newest {
		order = "DESC"
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT `+selectCols+` FROM wa_messages
		WHERE ($1 = '' OR chat_jid = $1) AND ($6 = '' OR account = $6) AND ($7 = '' OR network = $7)
		  AND ($2::timestamptz IS NULL OR ts > $2)
		  AND ($3::timestamptz IS NULL OR ts < $3)
		  AND ($4 = '' OR text ILIKE '%' || $4 || '%' OR transcript ILIKE '%' || $4 || '%')
		ORDER BY ts `+order+`, id, account LIMIT $5`), q.Chat, s.tp(q.After), s.tp(q.Before), q.Search, q.Limit, q.Account, q.Network)
	if err != nil {
		return nil, err
	}
	return scanMessages(rows)
}

type ChatQuery struct {
	Account string // "" = every account
	Network string // "" = every network
	Search  string // in the name or chat ID
	Limit   int
}

// ListChats lists chats, most recently active first.
func (s *Store) ListChats(ctx context.Context, q ChatQuery) ([]Chat, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	q.Limit = min(q.Limit, 500)
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT account, network, jid, name, is_group, last_message_at FROM wa_chats
		WHERE ($1 = '' OR name ILIKE '%' || $1 || '%' OR jid ILIKE '%' || $1 || '%') AND ($3 = '' OR account = $3)
		  AND ($4 = '' OR network = $4)
		  -- Telegram lists chats whose only entries are service messages ("joined Telegram", calls): leave those out.
		  AND (network <> 'telegram' OR EXISTS (SELECT 1 FROM wa_messages m
		       WHERE m.account = wa_chats.account AND m.chat_jid = wa_chats.jid))
		ORDER BY last_message_at IS NULL, last_message_at DESC LIMIT $2`), q.Search, q.Limit, q.Account, q.Network)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		var c Chat
		var at time.Time
		ts := &timeScanner{t: &at}
		if err := rows.Scan(&c.Account, &c.Network, &c.JID, &c.Name, &c.IsGroup, ts); err != nil {
			return nil, err
		}
		if ts.valid {
			c.LastMessageAt = &at
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
