package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// The composite primary key supports lookup by run. Incident, owner and
// sequence are taken from the existing turn through the run_id foreign key.
const receiptSchema = `
CREATE TABLE IF NOT EXISTS incident_source_receipts (
    run_id TEXT NOT NULL REFERENCES incident_turns(run_id),
    source_id TEXT NOT NULL, frame TEXT NOT NULL, archive TEXT NOT NULL, metadata TEXT NOT NULL,
    PRIMARY KEY (run_id, source_id));
`

var ErrReceiptLease = errors.New("source receipt requires an active turn lease")

type ReceiptFrame struct {
	Scope  Scope           `json:"scope"`
	Intent json.RawMessage `json:"intent"`
}

type InterruptedReceipt struct {
	Turn     Turn
	SourceID string
	Frame    ReceiptFrame
	Archive  string
	Meta     archive.Meta
	Invalid  error
}

// CommitReceipt registers an original after the archive has published its
// bytes. The existing turn is the source of truth for ownership and lease.
func (s *Store) CommitReceipt(ctx context.Context, turn Turn, frame ReceiptFrame, root string, meta archive.Meta) error {
	if !frame.Scope.Window.Valid() || !archive.ValidSourceID(meta.ID) || meta.Status != "ok" || meta.Origin != nil ||
		meta.Hash == "" || !filepath.IsAbs(root) || filepath.Clean(meta.RawPath) != filepath.Join(root, "sources", meta.ID+".json") {
		return errors.New("invalid successful source receipt")
	}
	encodedFrame, err := contract.JSON(frame)
	if err != nil {
		return err
	}
	encodedMeta, err := contract.JSON(meta)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(conn *sql.Conn) error {
		var active int
		err := conn.QueryRowContext(ctx, `SELECT 1 FROM incident_turns
			WHERE run_id=? AND incident_id=? AND owner=? AND seq=? AND status='running' AND lease_until>?`,
			turn.RunID, turn.IncidentID, turn.Owner, turn.Seq, unixNow()).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReceiptLease
		}
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO incident_source_receipts (run_id,source_id,frame,archive,metadata)
			VALUES (?,?,?,?,?) ON CONFLICT (run_id,source_id) DO NOTHING`,
			turn.RunID, meta.ID, string(encodedFrame), root, string(encodedMeta))
		return err
	})
}

func (s *Store) InterruptedReceipts(ctx context.Context, current Turn) ([]InterruptedReceipt, error) {
	if current.Seq <= 1 {
		return nil, nil
	}
	if s.readonly {
		var present int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema
			WHERE type='table' AND name='incident_source_receipts'`).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.run_id, t.seq, t.message_id, r.source_id, r.frame, r.archive, r.metadata
		FROM incident_turns t JOIN incident_source_receipts r ON r.run_id=t.run_id
		WHERE t.incident_id=? AND t.owner=? AND t.seq<? AND t.status='interrupted'
		ORDER BY t.seq DESC, r.source_id`, current.IncidentID, current.Owner, current.Seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []InterruptedReceipt
	for rows.Next() {
		item := InterruptedReceipt{Turn: Turn{IncidentID: current.IncidentID, Owner: current.Owner}}
		var frame, meta string
		if err = rows.Scan(&item.Turn.RunID, &item.Turn.Seq, &item.Turn.MessageID, &item.SourceID, &frame, &item.Archive, &meta); err != nil {
			return receipts, err
		}
		if err = contract.Decode([]byte(frame), &item.Frame); err != nil {
			item.Invalid = fmt.Errorf("decode receipt frame: %w", err)
		} else if err = contract.Decode([]byte(meta), &item.Meta); err != nil {
			item.Invalid = fmt.Errorf("decode receipt metadata: %w", err)
		}
		receipts = append(receipts, item)
	}
	return receipts, rows.Err()
}

var ErrOriginalHash = errors.New("original source hash differs from the committed receipt")

func (r InterruptedReceipt) Original() (archive.Source, error) {
	if r.Invalid != nil {
		return archive.Source{}, r.Invalid
	}
	root := filepath.Clean(nativePath(r.Archive))
	if !archive.ValidSourceID(r.SourceID) || r.Meta.ID != r.SourceID || r.Meta.Status != "ok" || r.Meta.Origin != nil ||
		r.Meta.Hash == "" || !r.Frame.Scope.Window.Valid() ||
		filepath.Clean(nativePath(r.Meta.RawPath)) != filepath.Join(root, "sources", r.SourceID+".json") {
		return archive.Source{}, errors.New("source identity, path or scope disagrees with the committed receipt")
	}
	ref := Reference{ID: r.SourceID, Meta: r.Meta, Hash: r.Meta.Hash}
	source, err := readReference(ref, r.Turn, r.Archive, "")
	if err != nil {
		return archive.Source{}, err
	}
	if archive.Hash(source.Raw) != ref.Hash || !json.Valid(source.Raw) {
		return archive.Source{}, ErrOriginalHash
	}
	source.Origin["interrupted"] = true
	return source, nil
}
