package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// SourceStorageVersion marks originals whose bytes are committed to SQLite.
// Older records keep their file-only format and are read through the legacy
// restricted path with hash verification.
const SourceStorageVersion = 2

// Bodies live in their own table so listing sources never loads curves.
// Facts are per-series projections; a receipt may legitimately have none.
const sourceSchema = `
CREATE TABLE IF NOT EXISTS run_sources (
    run_id TEXT NOT NULL REFERENCES incident_turns(run_id),
    source_id TEXT NOT NULL, storage_version INTEGER NOT NULL,
    family TEXT NOT NULL, tool TEXT NOT NULL, status TEXT NOT NULL, query_id TEXT NOT NULL,
    arguments TEXT NOT NULL, metadata TEXT NOT NULL, sha256 TEXT NOT NULL, size INTEGER NOT NULL,
    reusable INTEGER NOT NULL, recorded_at REAL NOT NULL,
    PRIMARY KEY (run_id, source_id));
CREATE TABLE IF NOT EXISTS run_source_bodies (
    run_id TEXT NOT NULL, source_id TEXT NOT NULL, body BLOB NOT NULL,
    PRIMARY KEY (run_id, source_id),
    FOREIGN KEY (run_id, source_id) REFERENCES run_sources(run_id, source_id));
CREATE TABLE IF NOT EXISTS run_source_facts (
    run_id TEXT NOT NULL, source_id TEXT NOT NULL, seq INTEGER NOT NULL,
    client TEXT NOT NULL, server TEXT NOT NULL, metric TEXT NOT NULL, unit TEXT NOT NULL,
    window_start INTEGER NOT NULL, window_end INTEGER NOT NULL, step_seconds INTEGER NOT NULL,
    pointer TEXT NOT NULL, samples INTEGER NOT NULL, coverage TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1, superseded_by TEXT,
    PRIMARY KEY (run_id, source_id, seq),
    FOREIGN KEY (run_id, source_id) REFERENCES run_sources(run_id, source_id));
`

// SourceRecord is one redacted receipt ready to commit. Receipt is set only
// when the source also qualifies for interrupted-run reuse.
type SourceRecord struct {
	Meta    archive.Meta
	Raw     []byte
	Facts   []archive.SeriesFact
	Receipt *ReceiptFrame
	Root    string
}

var ErrSourceConflict = errors.New("source already committed with different content")

// CommitSource stores the original, its metadata, extracted facts and any
// recovery registration in one short transaction under the turn lease.
func (s *Store) CommitSource(ctx context.Context, turn Turn, rec SourceRecord) error {
	meta := rec.Meta
	if !archive.ValidSourceID(meta.ID) || meta.Hash == "" || archive.Hash(rec.Raw) != meta.Hash {
		return errors.New("invalid source record")
	}
	if rec.Receipt != nil {
		if err := validReceipt(*rec.Receipt, rec.Root, meta); err != nil {
			return err
		}
	}
	encodedMeta, err := contract.JSON(meta)
	if err != nil {
		return err
	}
	args, err := contract.JSON(meta.Arguments)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(conn *sql.Conn) error {
		if err := activeLease(ctx, conn, turn); err != nil {
			return err
		}
		var existing string
		err := conn.QueryRowContext(ctx, "SELECT sha256 FROM run_sources WHERE run_id=? AND source_id=?", turn.RunID, meta.ID).Scan(&existing)
		if err == nil {
			if existing != meta.Hash {
				return ErrSourceConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO run_sources
			(run_id,source_id,storage_version,family,tool,status,query_id,arguments,metadata,sha256,size,reusable,recorded_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, turn.RunID, meta.ID, SourceStorageVersion, meta.Family, meta.Tool, meta.Status,
			meta.QueryID, string(args), string(encodedMeta), meta.Hash, len(rec.Raw), rec.Receipt != nil, unixNow())
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "INSERT INTO run_source_bodies (run_id,source_id,body) VALUES (?,?,?)", turn.RunID, meta.ID, rec.Raw); err != nil {
			return err
		}
		if err = insertFacts(ctx, conn, turn.RunID, meta.ID, rec.Facts); err != nil {
			return err
		}
		if rec.Receipt == nil {
			return nil
		}
		return insertReceipt(ctx, conn, turn.RunID, *rec.Receipt, rec.Root, meta)
	})
}

func insertFacts(ctx context.Context, conn *sql.Conn, run, source string, facts []archive.SeriesFact) error {
	for i, fact := range facts {
		coverage, err := contract.JSON(fact.Coverage)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO run_source_facts
			(run_id,source_id,seq,client,server,metric,unit,window_start,window_end,step_seconds,pointer,samples,coverage)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, run, source, i, fact.Client, fact.Server, fact.Metric, fact.Unit,
			fact.Window.Start, fact.Window.End, fact.Step, fact.Pointer, fact.Samples, string(coverage))
		if err != nil {
			return err
		}
	}
	return nil
}

func activeLease(ctx context.Context, conn *sql.Conn, turn Turn) error {
	var active int
	err := conn.QueryRowContext(ctx, `SELECT 1 FROM incident_turns
		WHERE run_id=? AND incident_id=? AND owner=? AND seq=? AND status='running' AND lease_until>?`,
		turn.RunID, turn.IncidentID, turn.Owner, turn.Seq, unixNow()).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReceiptLease
	}
	return err
}

func (s *Store) hasTable(ctx context.Context, name string) (bool, error) {
	var present int
	err := s.read.QueryRowContext(ctx, "SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?", name).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

var ErrSourceUnavailable = errors.New("committed source is unavailable or failed verification")

// committedSource reads a version-2 original. found reports whether the
// database owns this source; a found record never falls back to files.
func (s *Store) committedSource(ctx context.Context, run, id string) (archive.Meta, []byte, bool, error) {
	if s == nil {
		return archive.Meta{}, nil, false, nil
	}
	if present, err := s.hasTable(ctx, "run_sources"); err != nil || !present {
		return archive.Meta{}, nil, false, err
	}
	var encoded, hash string
	var body []byte
	err := s.read.QueryRowContext(ctx, `SELECT s.metadata, s.sha256, b.body FROM run_sources s
		JOIN run_source_bodies b ON b.run_id=s.run_id AND b.source_id=s.source_id
		WHERE s.run_id=? AND s.source_id=?`, run, id).Scan(&encoded, &hash, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return archive.Meta{}, nil, false, nil
	}
	if err != nil {
		return archive.Meta{}, nil, true, err
	}
	var meta archive.Meta
	if contract.Decode([]byte(encoded), &meta) != nil || meta.ID != id || meta.Hash != hash {
		return archive.Meta{}, nil, true, ErrSourceUnavailable
	}
	if archive.Hash(body) != hash {
		return archive.Meta{}, nil, true, fmt.Errorf("%w: %w", ErrSourceUnavailable, ErrOriginalHash)
	}
	return meta, body, true, nil
}

// readReference is the single resolution rule for historical, interrupted,
// preview and scoring readers. Version-2 sources come from SQLite; legacy
// sources keep the restricted archive path. Both must match the saved hash.
func (s *Store) readReference(ctx context.Context, ref Reference, turn Turn, root, reference string) (archive.Source, error) {
	origin := contract.Object{"run_id": turn.RunID, "seq": turn.Seq, "message_id": turn.MessageID}
	dbMeta, raw, found, err := s.committedSource(ctx, turn.RunID, ref.ID)
	if found {
		if err != nil {
			return archive.Source{}, err
		}
		if archive.Hash(raw) != ref.Hash {
			return archive.Source{}, ErrOriginalHash
		}
		ref.Meta.ID, ref.Meta.Hash, ref.Meta.RawPath, ref.Meta.Origin = ref.ID, ref.Hash, dbMeta.RawPath, origin
		return archive.Source{Meta: ref.Meta, Raw: raw}, nil
	}
	if err != nil {
		return archive.Source{}, err
	}
	if ref.Meta.StorageVersion >= SourceStorageVersion {
		return archive.Source{}, ErrSourceUnavailable
	}
	path, err := Original(root, reference, ref.ID)
	if err != nil {
		return archive.Source{}, err
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		return archive.Source{}, err
	}
	if archive.Hash(raw) != ref.Hash {
		return archive.Source{}, ErrOriginalHash
	}
	ref.Meta.ID, ref.Meta.Hash, ref.Meta.RawPath, ref.Meta.Origin = ref.ID, ref.Hash, path, origin
	return archive.Source{Meta: ref.Meta, Raw: raw}, nil
}

// ReadOriginal resolves an original that belongs to turn after verifying it
// against the hash recorded by the caller's delivery or memory.
func (s *Store) ReadOriginal(ctx context.Context, turn Turn, meta archive.Meta, reference string) (archive.Source, error) {
	if meta.Hash == "" {
		return archive.Source{}, fmt.Errorf("source %s has no recorded hash", meta.ID)
	}
	root := turn.Saved().Archive
	if root == "" && meta.RawPath != "" {
		root = filepath.Dir(filepath.Dir(nativePath(meta.RawPath)))
	}
	return s.readReference(ctx, Reference{ID: meta.ID, Meta: meta, Hash: meta.Hash}, turn, root, reference)
}
