package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestSQLiteSourcesFactsTasksAndStrictV2Fallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "workspace.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mode, err := s.JournalMode(ctx)
	if err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal mode = %q, err = %v", mode, err)
	}

	first, err := s.Admit(ctx, "owner-a", []string{"*"}, contract.Input{
		"task": "check frontend", "target_resource": "client",
		"query_window": contract.Object{"start": 60, "end": 180},
	})
	if err != nil || !first.New {
		t.Fatalf("admit = %+v, err = %v", first, err)
	}

	archDir := filepath.Join(dir, "run1")
	a, err := archive.Open(archDir, archive.Event{RunID: first.RunID}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Journal.Close()

	raw := json.RawMessage(`{"isError":false,"structuredContent":{"data":{"time":{"start":60,"end":180,"tzOffsetMinutes":480},"queryMeta":{"requested":{"datasetId":"app-path","time":{"start":60,"end":180},"filters":[{"field":"auto_service_0","op":"eq","values":["client"]},{"field":"auto_service_1","op":"eq","values":["frontend"]}]},"constructed":{"appliedFilters":[{"field":"auto_service_0","op":"eq","values":["client"]},{"field":"auto_service_1","op":"eq","values":["frontend"]}],"requests":[{"source":{"database":"m","table":"t"},"interval":60,"dataSource":"1m","groupBy":["toi"]}]}},"charts":[{"metricKey":"server_response_time","unit":"µs","series":[{"points":[[60000,10],[120000,20],[180000,30]]}]}]}}}`)
	meta := archive.Meta{
		StorageVersion: SourceStorageVersion,
		Family:         "business",
		Tool:           "insights_metric_history",
		Status:         "ok",
		QueryID:        "qry_1",
		Arguments: contract.Object{
			"client": "client", "server": "frontend", "datasetId": "app-path",
			"metrics": []any{"server_response_time"}, "time": contract.Object{"start": 60, "end": 180},
		},
		Context: contract.Object{"mcp_url": "http://mcp.invalid", "configured_backend": "kylin"},
	}
	prepared, err := a.Prepare(meta, raw)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.RawPath != "" {
		t.Fatalf("Prepare unexpectedly set RawPath: %q", prepared.RawPath)
	}
	facts := archive.ExtractFacts(prepared)
	if len(facts) != 1 || facts[0].Samples != 3 || facts[0].Server != "frontend" {
		t.Fatalf("facts = %+v", facts)
	}
	frame := ReceiptFrame{Scope: Scope{Resource: "client", Window: contract.Window{Start: 60, End: 180}}, Intent: []byte(`{"kind":"temporal_comparison"}`)}

	// Force the third insert to fail after metadata and body have been written.
	if _, err = s.db.ExecContext(ctx, "CREATE TEMP TRIGGER fail_fact BEFORE INSERT ON run_source_facts BEGIN SELECT RAISE(ABORT, 'test rollback'); END"); err != nil {
		t.Fatal(err)
	}
	err = s.CommitSource(ctx, first.Turn, SourceRecord{Meta: prepared.Meta, Raw: prepared.Raw, Facts: facts, Receipt: &frame, Root: a.Root})
	if err == nil || !strings.Contains(err.Error(), "test rollback") {
		t.Fatalf("expected injected failure, got %v", err)
	}
	for _, table := range []string{"run_sources", "run_source_bodies", "run_source_facts"} {
		var n int
		if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE run_id=?", first.RunID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("rollback %s: count=%d err=%v", table, n, err)
		}
	}
	if _, err = s.db.ExecContext(ctx, "DROP TRIGGER fail_fact"); err != nil {
		t.Fatal(err)
	}

	err = s.CommitSource(ctx, first.Turn, SourceRecord{Meta: prepared.Meta, Raw: prepared.Raw, Facts: facts, Receipt: &frame, Root: a.Root})
	if err != nil {
		t.Fatal(err)
	}
	other := prepared
	other.Raw = []byte(`{"tampered":true}`)
	other.Hash = archive.Hash(other.Raw)
	if err = s.CommitSource(ctx, first.Turn, SourceRecord{Meta: other.Meta, Raw: other.Raw}); !errors.Is(err, ErrSourceConflict) {
		t.Fatalf("expected ErrSourceConflict, got %v", err)
	}

	// Commit a task linking to the DB-only source.
	if err = s.CommitTask(ctx, first.Turn, TaskRecord{
		TaskID: "task_1", Family: "business", ReturnMode: "first_result", Status: "ok", Assessment: "complete",
		Sources: []TaskSourceRef{{SourceID: prepared.ID, OriginRunID: first.RunID}},
	}); err != nil {
		t.Fatal(err)
	}
	tasks, err := s.RunTasks(ctx, first.RunID)
	if err != nil || len(tasks) != 1 || len(tasks[0].Sources) != 1 || tasks[0].Sources[0].SourceID != prepared.ID {
		t.Fatalf("tasks = %+v, err = %v", tasks, err)
	}

	// Simulate crash before delivery and restart on turn 2 with NO file on disk.
	if err = s.Interrupt(ctx, first.Turn); err != nil {
		t.Fatal(err)
	}
	second, err := s.Admit(ctx, "owner-a", []string{"*"}, contract.Input{"incident_id": first.IncidentID, "task": "继续"})
	if err != nil || !second.New {
		t.Fatalf("second admit = %+v, err = %v", second, err)
	}
	receipts, err := s.InterruptedReceipts(ctx, second.Turn)
	if err != nil || len(receipts) != 1 {
		t.Fatalf("receipts = %+v, err = %v", receipts, err)
	}
	restored, err := receipts[0].Original()
	if err != nil || archive.Hash(restored.Raw) != prepared.Hash || restored.RawPath != "" {
		t.Fatalf("DB-only restore failed: %+v, err = %v", restored.Meta, err)
	}

	// MountHistory also reads DB-only v2 sources from delivered turns.
	deliveryBytes := []byte(`{"final_report":{"run_id":"` + first.RunID + `","incident_id":"` + first.IncidentID + `","body":"ok"}}`)
	memBytes, _ := contract.JSON(Saved{
		Frame:   contract.Object{"scope": Scope{Resource: "client", Window: contract.Window{Start: 60, End: 180}}},
		Body:    "ok",
		Refs:    []Reference{{ID: prepared.ID, Meta: prepared.Meta, Hash: prepared.Hash}},
		Archive: a.Root,
	})
	if _, err = s.db.ExecContext(ctx, "UPDATE incident_turns SET status='running' WHERE run_id=?", first.RunID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Deliver(ctx, first.Turn, deliveryBytes, memBytes, nil); err != nil || !ok {
		t.Fatalf("deliver = %v, %v", ok, err)
	}
	arch2, err := archive.Open(filepath.Join(dir, "run2"), archive.Event{RunID: second.RunID}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer arch2.Journal.Close()
	conf := config.Config{Namespaces: []string{"*"}, Business: config.Endpoint{URL: "http://mcp.invalid", Backend: "kylin"}}
	s.MountHistory(ctx, arch2, []Turn{{IncidentID: first.IncidentID, Seq: 1, RunID: first.RunID, Owner: "owner-a", Status: "delivered", Memory: memBytes}},
		Scope{Resource: "client", Window: contract.Window{Start: 60, End: 180}}, conf, "")
	if mounted, ok := arch2.Get(prepared.ID); !ok || archive.Hash(mounted.Raw) != prepared.Hash {
		t.Fatalf("MountHistory failed on DB-only v2 source: ok=%v", ok)
	}

	// Missing DB record for v2 must NEVER fall back to an unverified disk file.
	if err = os.MkdirAll(filepath.Join(a.Root, "sources"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(a.Root, "sources", prepared.ID+".json"), prepared.Raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM run_source_bodies WHERE run_id=? AND source_id=?", first.RunID, prepared.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadOriginal(ctx, first.Turn, prepared.Meta, ""); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("expected ErrSourceUnavailable instead of disk fallback, got %v", err)
	}

	// Tampered DB bytes must return ErrOriginalHash.
	if _, err = s.db.ExecContext(ctx, "INSERT INTO run_source_bodies (run_id,source_id,body) VALUES (?,?,?)", first.RunID, prepared.ID, []byte(`{"bad":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadOriginal(ctx, first.Turn, prepared.Meta, ""); !errors.Is(err, ErrOriginalHash) {
		t.Fatalf("expected ErrOriginalHash on tampered DB body, got %v", err)
	}
}
