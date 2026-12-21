package store

import (
	"context"
	"database/sql"
	"errors"
)

// Telegram's login session and sync state, one row set per account (see the tg_* tables in store.go).
// A session is as powerful as a password: it lives in the database next to WhatsApp's keys.

func (s *Store) TGSession(ctx context.Context, account string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, s.q(`SELECT data FROM tg_sessions WHERE account = $1`), account).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return data, err
}

func (s *Store) SetTGSession(ctx context.Context, account string, data []byte) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO tg_sessions (account, data) VALUES ($1, $2)
		ON CONFLICT (account) DO UPDATE SET data = excluded.data`), account, data)
	return err
}

// TGState is where syncing left off (Telegram's pts, qts, date and seq counters).
type TGState struct {
	Pts, Qts, Date, Seq int64
}

// TGState returns the account's sync state; ok is false when there is none yet.
func (s *Store) TGState(ctx context.Context, account string) (st TGState, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, s.q(`SELECT pts, qts, date, seq FROM tg_state WHERE account = $1`), account).
		Scan(&st.Pts, &st.Qts, &st.Date, &st.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return st, false, nil
	}
	return st, err == nil, err
}

func (s *Store) SetTGState(ctx context.Context, account string, st TGState) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO tg_state (account, pts, qts, date, seq) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (account) DO UPDATE SET pts = excluded.pts, qts = excluded.qts, date = excluded.date, seq = excluded.seq`),
		account, st.Pts, st.Qts, st.Date, st.Seq)
	return err
}

// SetTGStateField changes one counter (pts, qts, date or seq). The row must exist (SetTGState makes it).
func (s *Store) SetTGStateField(ctx context.Context, account, field string, v int64) error {
	switch field {
	case "pts", "qts", "date", "seq":
	default:
		return errors.New("unknown Telegram state field " + field)
	}
	_, err := s.db.ExecContext(ctx, s.q(`UPDATE tg_state SET `+field+` = $2 WHERE account = $1`), account, v)
	return err
}

func (s *Store) TGChannelPts(ctx context.Context, account string, channel int64) (pts int64, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, s.q(`SELECT pts FROM tg_channel_state WHERE account = $1 AND channel = $2`), account, channel).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return pts, err == nil, err
}

func (s *Store) SetTGChannelPts(ctx context.Context, account string, channel, pts int64) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO tg_channel_state (account, channel, pts) VALUES ($1, $2, $3)
		ON CONFLICT (account, channel) DO UPDATE SET pts = excluded.pts`), account, channel, pts)
	return err
}

// TGChannels lists the channels whose state is kept, with their pts.
func (s *Store) TGChannels(ctx context.Context, account string) (map[int64]int64, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT channel, pts FROM tg_channel_state WHERE account = $1`), account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var ch, pts int64
		if err := rows.Scan(&ch, &pts); err != nil {
			return nil, err
		}
		out[ch] = pts
	}
	return out, rows.Err()
}

// TGAccessHash returns the access hash saved for a peer (a Bot API style ID: user 123, group -456, channel -1001234567890).
func (s *Store) TGAccessHash(ctx context.Context, account string, peer int64) (hash int64, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, s.q(`SELECT access_hash FROM tg_peers WHERE account = $1 AND peer = $2`), account, peer).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return hash, err == nil, err
}

func (s *Store) SetTGAccessHash(ctx context.Context, account string, peer, hash int64) error {
	_, err := s.db.ExecContext(ctx, s.q(`INSERT INTO tg_peers (account, peer, access_hash) VALUES ($1, $2, $3)
		ON CONFLICT (account, peer) DO UPDATE SET access_hash = excluded.access_hash`), account, peer, hash)
	return err
}

// TGHistoryKey is the wa_state key of how far fetching an account's older Telegram messages has got.
func TGHistoryKey(account string) string { return "tg_history:" + account }

var tgTables = []string{"tg_sessions", "tg_state", "tg_channel_state", "tg_peers"}

// RenameTGAccount moves a Telegram account's session and state to a new name (tg:new becomes tg:<phone> on login).
func (s *Store) RenameTGAccount(ctx context.Context, from, to string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range tgTables {
		if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM `+t+` WHERE account = $1`), to); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.q(`UPDATE `+t+` SET account = $2 WHERE account = $1`), from, to); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteTGAccount forgets a Telegram account's session and state (its chats and messages are kept).
func (s *Store) DeleteTGAccount(ctx context.Context, account string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range tgTables {
		if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM `+t+` WHERE account = $1`), account); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM wa_state WHERE key = $1`), TGHistoryKey(account)); err != nil {
		return err
	}
	return tx.Commit()
}

// TGAccounts lists the Telegram accounts that have a saved session.
func (s *Store) TGAccounts(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT account FROM tg_sessions ORDER BY account`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteMessagesByID marks Telegram messages deleted by ID alone. Telegram's delete update for private chats and basic
// groups names only message IDs, which are unique per account across those chats (not in channels and supergroups,
// whose deletes name the chat).
func (s *Store) DeleteMessagesByID(ctx context.Context, account string, ids []string) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, s.q(`UPDATE wa_messages SET deleted = true
			WHERE account = $1 AND id = $2 AND chat_jid LIKE 'tg:%' AND chat_jid NOT LIKE 'tg:-100%'`), account, id); err != nil {
			return err
		}
	}
	return nil
}
