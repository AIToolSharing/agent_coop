// Package store keeps the hub's state in one SQLite file: the event log, the sessions, and what the hub knows about each agent. It replaces the NATS stream and
// the KV buckets of the TypeScript hub.
//
// The store has no clock: the caller passes every time stamp. One connection serves all
// callers, so SQLite never answers "busy" inside the hub; other processes (the admin
// commands) wait up to the busy timeout.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AIToolSharing/agent_coop/internal/wire"
	_ "modernc.org/sqlite" // the database/sql driver "sqlite"
)

var (
	// ErrExists means the session exists.
	ErrExists = errors.New("session exists")
	// ErrNotFound means there is no such session.
	ErrNotFound = errors.New("no such session")
)

// Store is one open database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value INTEGER NOT NULL
);
INSERT OR IGNORE INTO meta (key, value) VALUES ('revision', 0);
CREATE TABLE IF NOT EXISTS events (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	sid     TEXT NOT NULL,
	kind    TEXT NOT NULL,
	subject TEXT NOT NULL,
	payload BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS events_by_session ON events (sid, kind, seq);
CREATE TABLE IF NOT EXISTS sessions (
	sid        TEXT PRIMARY KEY,
	status     TEXT NOT NULL,
	title      TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	closed_at  TEXT NOT NULL DEFAULT '',
	revision   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS known (
	sid      TEXT NOT NULL,
	agent    TEXT NOT NULL,
	state    TEXT NOT NULL,
	note     TEXT NOT NULL DEFAULT '',
	seen_seq INTEGER NOT NULL,
	PRIMARY KEY (sid, agent)
);
`

// A database of an earlier version has more: the tables kicks and tokens, the column
// known.gate, and closed sessions (sessions.status, sessions.closed_at). This version does not
// read them.

// Open opens or creates the database at path, with its directory.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// WAL lets the admin commands read while the hub writes. An immediate transaction takes
	// the write lock at BEGIN, so a writer waits (busy timeout) in place of a late "busy".
	dsn := path + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + machineSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: schema: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// tx runs fn in one write transaction.
func (s *Store) tx(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// bump gives the next revision. Every record write takes one, so the watch feed can
// keep the newest value of a key, also across a restart of the hub.
func bump(tx *sql.Tx) (int64, error) {
	var rev int64
	err := tx.QueryRow(`UPDATE meta SET value = value + 1 WHERE key = 'revision' RETURNING value`).Scan(&rev)
	return rev, err
}

// NextRevision takes one revision for a record that lives outside the store (presence).
func (s *Store) NextRevision() (int64, error) {
	var rev int64
	err := s.tx(func(tx *sql.Tx) (err error) {
		rev, err = bump(tx)
		return err
	})
	return rev, err
}

// --- Events --------------------------------------------------------------------------------

// Known is the state and note of an agent, for Append.
type Known struct {
	State, Note string
}

// Append writes one event and gives its sequence, the message id. With seen, the sender has
// seen the log up to this event (a join, a delivery report, a leave). With k, the sender's
// state and note are set. Both go into the same transaction as the event.
func (s *Store) Append(e wire.Event, seen bool, k *Known) (int64, error) {
	subject, payload, err := wire.EncodeEvent(e)
	if err != nil {
		return 0, err
	}
	var seq int64
	err = s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO events (sid, kind, subject, payload) VALUES (?, ?, ?, ?)`, e.SID, e.Kind, subject, payload)
		if err != nil {
			return err
		}
		if seq, err = res.LastInsertId(); err != nil {
			return err
		}
		if !seen && k == nil {
			return nil
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO known (sid, agent, state, note, seen_seq) VALUES (?, ?, 'idle', '', 0)`, e.SID, e.From); err != nil {
			return err
		}
		if seen {
			if _, err := tx.Exec(`UPDATE known SET seen_seq = MAX(seen_seq, ?) WHERE sid = ? AND agent = ?`, seq, e.SID, e.From); err != nil {
				return err
			}
		}
		if k != nil {
			if _, err := tx.Exec(`UPDATE known SET state = ?, note = ? WHERE sid = ? AND agent = ?`, k.State, k.Note, e.SID, e.From); err != nil {
				return err
			}
		}
		return nil
	})
	return seq, err
}

// LastSeq gives the sequence of the newest event ever written, or 0.
func (s *Store) LastSeq() (int64, error) {
	var seq int64
	err := s.db.QueryRow(`SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'events'), 0)`).Scan(&seq)
	return seq, err
}

// Events gives the events of a session with a sequence in [from, to], oldest first. With
// kinds, only those kinds (msg, evt, board).
func (s *Store) Events(sid string, from, to int64, kinds ...string) ([]wire.Event, error) {
	q := `SELECT seq, subject, payload FROM events WHERE sid = ? AND seq BETWEEN ? AND ?`
	args := []any{sid, from, to}
	if len(kinds) > 0 {
		q += ` AND kind IN (?` + strings.Repeat(", ?", len(kinds)-1) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	rows, err := s.rows(q+` ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	out := make([]wire.Event, 0, len(rows))
	for _, r := range rows {
		if e, ok := wire.DecodeEvent(r.Subject, r.Payload, r.Seq); ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// LastEvent gives the newest event of one kind in a session, or false.
func (s *Store) LastEvent(sid, kind string) (wire.Event, bool, error) {
	rows, err := s.rows(`SELECT seq, subject, payload FROM events WHERE sid = ? AND kind = ? ORDER BY seq DESC LIMIT 1`, sid, kind)
	if err != nil || len(rows) == 0 {
		return wire.Event{}, false, err
	}
	e, ok := wire.DecodeEvent(rows[0].Subject, rows[0].Payload, rows[0].Seq)
	return e, ok, nil
}

// Row is one event in its wire form: the subject and the payload, as the watch feed
// sends it.
type Row struct {
	Seq     int64
	Subject string
	Payload []byte
}

// Rows gives the events of every session with a sequence in [from, to], oldest first.
func (s *Store) Rows(from, to int64) ([]Row, error) {
	return s.rows(`SELECT seq, subject, payload FROM events WHERE seq BETWEEN ? AND ? ORDER BY seq`, from, to)
}

func (s *Store) rows(q string, args ...any) ([]Row, error) {
	rs, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []Row
	for rs.Next() {
		var r Row
		if err := rs.Scan(&r.Seq, &r.Subject, &r.Payload); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// --- Sessions ------------------------------------------------------------------------------

// SessionRow is one session with the revision of its record.
type SessionRow struct {
	SID      string
	Record   wire.SessionRecord
	Revision int64
}

const sessionColumns = `sid, created_at, revision`

func scanSession(sc interface{ Scan(...any) error }) (SessionRow, error) {
	var r SessionRow
	err := sc.Scan(&r.SID, &r.Record.CreatedAt, &r.Revision)
	return r, err
}

// Session gives one session, or false.
func (s *Store) Session(sid string) (SessionRow, bool, error) {
	r, err := scanSession(s.db.QueryRow(`SELECT `+sessionColumns+` FROM sessions WHERE sid = ?`, sid))
	if errors.Is(err, sql.ErrNoRows) {
		return SessionRow{}, false, nil
	}
	return r, err == nil, err
}

// Sessions gives every session, by id.
func (s *Store) Sessions() ([]SessionRow, error) {
	rs, err := s.db.Query(`SELECT ` + sessionColumns + ` FROM sessions ORDER BY sid`)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []SessionRow
	for rs.Next() {
		r, err := scanSession(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// CreateSession makes a session. ErrExists when there is one.
func (s *Store) CreateSession(sid, at string) (SessionRow, error) {
	var row SessionRow
	err := s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE sid = ?`, sid).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrExists
		}
		rev, err := bump(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO sessions (sid, status, created_at, closed_at, revision) VALUES (?, 'open', ?, '', ?)`, sid, at, rev)
		row = SessionRow{SID: sid, Record: wire.SessionRecord{CreatedAt: at}, Revision: rev}
		return err
	})
	return row, err
}

// DeleteSession removes a session with its events and known agents. It gives the revision of
// the removal. ErrNotFound for an unknown session.
func (s *Store) DeleteSession(sid string) (rev int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM sessions WHERE sid = ?`, sid).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if rev, err = bump(tx); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM events WHERE sid = ?`,
			`DELETE FROM known WHERE sid = ?`,
			`DELETE FROM sessions WHERE sid = ?`,
		} {
			if _, err := tx.Exec(q, sid); err != nil {
				return err
			}
		}
		return nil
	})
	return rev, err
}

// --- Known agents --------------------------------------------------------------------------

// KnownRow is an agent that was in a session: its last state, and how far it saw the log.
type KnownRow struct {
	SID     string
	Agent   string // agent@machine
	State   string
	Note    string
	SeenSeq int64
}

const knownColumns = `sid, agent, state, note, seen_seq`

func scanKnown(sc interface{ Scan(...any) error }) (KnownRow, error) {
	var k KnownRow
	err := sc.Scan(&k.SID, &k.Agent, &k.State, &k.Note, &k.SeenSeq)
	return k, err
}

// Known gives every agent that was in sid, by address.
func (s *Store) Known(sid string) ([]KnownRow, error) {
	rs, err := s.db.Query(`SELECT `+knownColumns+` FROM known WHERE sid = ? ORDER BY agent`, sid)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []KnownRow
	for rs.Next() {
		k, err := scanKnown(rs)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rs.Err()
}

// KnownAgent gives one known agent of sid, or false.
func (s *Store) KnownAgent(sid, agent string) (KnownRow, bool, error) {
	k, err := scanKnown(s.db.QueryRow(`SELECT `+knownColumns+` FROM known WHERE sid = ? AND agent = ?`, sid, agent))
	if errors.Is(err, sql.ErrNoRows) {
		return KnownRow{}, false, nil
	}
	return k, err == nil, err
}
