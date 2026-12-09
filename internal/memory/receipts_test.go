package memory

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestSourceReceiptLeaseAndInterruptedSelection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "workspace.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, err := s.Admit(ctx, "receipt-owner", []string{"*"}, contract.Input{"task": "first", "message_id": "original"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := archive.Open(filepath.Join(dir, "first"), archive.Event{RunID: old.RunID}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Journal.Close()
	source, err := a.Store(archive.Meta{Tool: "insights_metric_history", Family: "business", Status: "ok"}, []byte(`{"data":[11.5]}`))
	if err != nil {
		t.Fatal(err)
	}
	frame := ReceiptFrame{Scope: Scope{Resource: "client", Window: contract.Window{Start: 60, End: 360}}, Intent: []byte(`{"kind":"temporal_comparison"}`)}
	forged := old.Turn
	forged.Owner = "other"
	if err = s.CommitReceipt(ctx, forged, frame, a.Root, source.Meta); !errors.Is(err, ErrReceiptLease) {
		t.Fatalf("other owner wrote a source: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err = s.CommitReceipt(ctx, old.Turn, frame, a.Root, source.Meta); err != nil {
			t.Fatal(err)
		}
	}
	before := old.Turn
	before.Seq++
	if receipts, err := s.InterruptedReceipts(ctx, before); err != nil || len(receipts) != 0 {
		t.Fatalf("running receipts became visible: %v %v", receipts, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE incident_turns SET lease_until=? WHERE run_id=?", unixNow()-1, old.RunID); err != nil {
		t.Fatal(err)
	}
	if err = s.CommitReceipt(ctx, old.Turn, frame, a.Root, source.Meta); !errors.Is(err, ErrReceiptLease) {
		t.Fatalf("expired writer wrote a source: %v", err)
	}
	newTurn, err := s.Admit(ctx, old.Owner, []string{"*"}, contract.Input{"incident_id": old.IncidentID, "task": "continue"})
	if err != nil || !newTurn.New {
		t.Fatalf("no next turn: %+v %v", newTurn, err)
	}
	receipts, err := s.InterruptedReceipts(ctx, newTurn.Turn)
	if err != nil || len(receipts) != 1 || receipts[0].SourceID != source.ID || receipts[0].Frame.Scope != frame.Scope {
		t.Fatalf("unexpected candidates: %+v %v", receipts, err)
	}
	original, err := receipts[0].Original()
	if err != nil || original.Origin["run_id"] != old.RunID || string(original.Raw) != string(source.Raw) {
		t.Fatalf("unavailable original: %+v %v", original, err)
	}
	wrong := newTurn.Turn
	wrong.Owner = "other"
	if receipts, err := s.InterruptedReceipts(ctx, wrong); err != nil || len(receipts) != 0 {
		t.Fatalf("cross-owner result: %+v %v", receipts, err)
	}
}
