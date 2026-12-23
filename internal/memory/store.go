// Package memory implements the Python-compatible incident turn database.
package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS incidents (id TEXT PRIMARY KEY, scope TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS incident_turns (
    incident_id TEXT NOT NULL REFERENCES incidents(id), seq INTEGER NOT NULL,
    message_id TEXT NOT NULL, run_id TEXT NOT NULL UNIQUE, owner TEXT NOT NULL,
    request_hash TEXT NOT NULL, input TEXT NOT NULL, status TEXT NOT NULL,
    lease_until REAL NOT NULL, delivery TEXT, memory TEXT, summary TEXT,
    PRIMARY KEY (incident_id, seq), UNIQUE (incident_id, message_id));
CREATE INDEX IF NOT EXISTS incident_first_message
    ON incident_turns(owner, message_id) WHERE seq=1;
`

// Store keeps one writer connection so transactions queue inside the process
// instead of contending for SQLite's single WAL writer lock. Reads use a
// separate pool and see every committed write.
type Store struct {
	db       *sql.DB
	read     *sql.DB
	readonly bool
}
type Turn struct {
	IncidentID string          `json:"incident_id"`
	Seq        int             `json:"seq"`
	MessageID  string          `json:"message_id"`
	RunID      string          `json:"run_id"`
	Owner      string          `json:"-"`
	Hash       string          `json:"-"`
	Input      json.RawMessage `json:"input"`
	Status     string          `json:"status"`
	LeaseUntil float64         `json:"lease_until"`
	Delivery   json.RawMessage `json:"delivery,omitempty"`
	Memory     json.RawMessage `json:"memory,omitempty"`
	Summary    json.RawMessage `json:"summary,omitempty"`
}

func Open(ctx context.Context, path string, readonly bool) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if !readonly {
		if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
			return nil, err
		}
	} else if _, err = os.Stat(abs); err != nil {
		return nil, err
	}
	if readonly {
		// An active database may still have committed pages in its WAL, so the
		// static-file immutable flag is not used.
		db, err := openPool(ctx, abs, 8, "mode", "ro")
		if err != nil {
			return nil, err
		}
		return &Store{db: db, read: db, readonly: true}, nil
	}
	writer, err := openPool(ctx, abs, 1, "", "")
	if err != nil {
		return nil, err
	}
	s := &Store{db: writer, read: writer}
	if err = s.enableWAL(ctx); err == nil {
		err = s.transaction(ctx, func(conn *sql.Conn) error {
			_, err := conn.ExecContext(ctx, schema+receiptSchema+sourceSchema+taskSchema)
			return err
		})
	}
	if err == nil {
		s.read, err = openPool(ctx, abs, 8, "mode", "ro")
	}
	if err != nil {
		writer.Close()
		return nil, err
	}
	return s, nil
}

func openPool(ctx context.Context, abs string, conns int, key, value string) (*sql.DB, error) {
	p := filepath.ToSlash(abs)
	if filepath.VolumeName(abs) != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{"_pragma": {"foreign_keys(1)", "busy_timeout(10000)"}}
	if key != "" {
		q.Set(key, value)
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(conns)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// enableWAL switches a writable database to WAL and verifies the result.
func (s *Store) enableWAL(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return errors.New("SQLite WAL mode is unavailable: " + mode)
	}
	return nil
}

// JournalMode reports the active journal mode for diagnostics and checks.
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.read.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
	return mode, err
}

func (s *Store) Close() error {
	var err error
	if s.read != s.db {
		err = s.read.Close()
	}
	return errors.Join(err, s.db.Close())
}

func (s *Store) transaction(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err = fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	committed = err == nil
	return err
}

const columns = `incident_id,seq,message_id,run_id,owner,request_hash,input,status,lease_until,delivery,memory,summary`

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}
type scanner interface{ Scan(...any) error }

func scan(row scanner) (Turn, error) {
	var t Turn
	var input string
	var delivery, memory, summary sql.NullString
	err := row.Scan(&t.IncidentID, &t.Seq, &t.MessageID, &t.RunID, &t.Owner, &t.Hash, &input, &t.Status, &t.LeaseUntil, &delivery, &memory, &summary)
	if err != nil {
		return t, err
	}
	t.Input = json.RawMessage(input)
	if delivery.Valid {
		t.Delivery = json.RawMessage(delivery.String)
	}
	if memory.Valid {
		t.Memory = json.RawMessage(memory.String)
	}
	if summary.Valid {
		t.Summary = json.RawMessage(summary.String)
	}
	return t, nil
}
func queryTurns(ctx context.Context, q queryer, where string, args ...any) ([]Turn, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+columns+" FROM incident_turns "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Turn{}
	for rows.Next() {
		t, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) History(ctx context.Context, owner, incident string) ([]Turn, error) {
	if incident != "" {
		return queryTurns(ctx, s.read, "WHERE owner=? AND incident_id=? ORDER BY seq", owner, incident)
	}
	return queryTurns(ctx, s.read, "WHERE owner=? ORDER BY rowid", owner)
}
func (s *Store) GetRun(ctx context.Context, owner, run string) (Turn, error) {
	return scan(s.read.QueryRowContext(ctx, "SELECT "+columns+" FROM incident_turns WHERE owner=? AND run_id=?", owner, run))
}

func (s *Store) update(ctx context.Context, sqlText string, args ...any) (bool, error) {
	result, err := s.db.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}
func IsMissing(err error) bool { return errors.Is(err, sql.ErrNoRows) }
