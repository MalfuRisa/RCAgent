package memory

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestConcurrentAdmissionAndLease(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "workspace.sqlite3")
	first, err := Open(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	input := contract.Input{"task": "test", "message_id": "stable"}
	results := make(chan Admission, 24)
	var wg sync.WaitGroup
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			a, err := s.Admit(ctx, "owner", []string{"*"}, input)
			if err != nil {
				t.Error(err)
				return
			}
			results <- a
		}([]*Store{first, second}[i%2])
	}
	wg.Wait()
	close(results)
	var admitted Admission
	count := 0
	for a := range results {
		if a.New {
			admitted = a
			count++
		}
	}
	if count != 1 {
		t.Fatalf("admitted %d", count)
	}
	if _, err = first.Admit(ctx, "owner", []string{"*"}, contract.Input{"task": "changed", "message_id": "stable"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict %v", err)
	}
	other := contract.Input{"task": "second", "incident_id": admitted.IncidentID}
	if a, err := second.Admit(ctx, "owner", []string{"*"}, other); err != nil || a.New || a.RunID != admitted.RunID {
		t.Fatalf("active turn %v %v", a, err)
	}
	if ok, err := first.Renew(ctx, admitted.Turn); err != nil || !ok {
		t.Fatalf("renew %v %v", ok, err)
	}
	_, err = first.db.ExecContext(ctx, "UPDATE incident_turns SET lease_until=? WHERE run_id=?", unixNow()-time.Second.Seconds(), admitted.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := first.Deliver(ctx, admitted.Turn, []byte("{}"), []byte("{}"), nil); err != nil || ok {
		t.Fatalf("expired writer %v %v", ok, err)
	}
	next, err := second.Admit(ctx, "owner", []string{"*"}, other)
	if err != nil || !next.New || next.Seq != 2 {
		t.Fatalf("replacement %v %v", next, err)
	}
	if ok, err := first.Deliver(ctx, next.Turn, []byte("{}"), []byte("{}"), nil); err != nil || !ok {
		t.Fatalf("delivery %v %v", ok, err)
	}
	history, err := second.History(ctx, "owner", admitted.IncidentID)
	if err != nil || len(history) != 2 || history[0].Status != "interrupted" || history[1].Status != "delivered" {
		t.Fatalf("history %+v %v", history, err)
	}
	if _, err := second.Admit(ctx, "other", []string{"*"}, other); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("owner %v", err)
	}
}

func TestPythonWorkspaceCompatibility(t *testing.T) {
	if path := os.Getenv("RCAGENT_TEST_CHILD_DB"); path != "" {
		ro, err := Open(context.Background(), path, true)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		rows := deliveredSample(t, ro)
		if len(rows) == 0 {
			t.Fatal("child opened an empty history")
		}
		return
	}
	reference := os.Getenv("RCAGENT_PYTHON_REFERENCE")
	if reference == "" {
		t.Skip("set RCAGENT_PYTHON_REFERENCE to check the local Python samples")
	}
	ctx := context.Background()
	original := filepath.Join(reference, "var", "web", "workspace", "workspace.sqlite3")
	data, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := Open(ctx, original, true)
	if err != nil {
		t.Fatal(err)
	}
	rows := deliveredSample(t, ro)
	current := rows[len(rows)-1]
	current.Seq++
	if receipts, err := ro.InterruptedReceipts(ctx, current); err != nil || len(receipts) != 0 {
		t.Fatalf("legacy readonly database returned %d recovery receipts: %v", len(receipts), err)
	}
	if _, err := ro.db.ExecContext(ctx, "CREATE TABLE rejected_probe (id TEXT)"); err == nil {
		t.Fatal("sample opened writable")
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		saved := row.Saved()
		for _, ref := range saved.Refs {
			path, err := Original(saved.Archive, reference, ref.ID)
			if err != nil {
				continue
			}
			bytes, err := os.ReadFile(path)
			if err == nil && archive.Hash(bytes) == ref.Hash && filepath.Clean(nativePath(saved.Archive)) != filepath.Dir(filepath.Dir(path)) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("no old archive pointer resolved to a verified original")
	}
	copyPath := filepath.Join(t.TempDir(), "workspace.sqlite3")
	if err := os.WriteFile(copyPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	rw, err := Open(ctx, copyPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveredSample(t, rw)) != len(rows) {
		t.Fatal("sample history changed")
	}
	a, err := rw.Admit(ctx, "go-test", []string{"*"}, contract.Input{"task": "copy probe"})
	if err != nil || !a.New {
		t.Fatalf("write to sample copy %v", err)
	}
	if err = rw.Close(); err != nil {
		t.Fatal(err)
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(testExe, "-test.run=^TestPythonWorkspaceCompatibility$")
	child.Env = append(os.Environ(), "RCAGENT_TEST_CHILD_DB="+copyPath)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("child %v: %s", err, out)
	}
	after, err := os.ReadFile(original)
	if err != nil || archive.Hash(after) != archive.Hash(data) {
		t.Fatal("original sample changed")
	}
}

func deliveredSample(t *testing.T, s *Store) []Turn {
	t.Helper()
	ctx := context.Background()
	var owner, incident string
	err := s.db.QueryRowContext(ctx, "SELECT owner,incident_id FROM incident_turns WHERE status='delivered' ORDER BY rowid LIMIT 1").Scan(&owner, &incident)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.History(ctx, owner, incident)
	if err != nil || len(rows) == 0 || rows[0].Saved().Body == "" {
		t.Fatalf("Python history decode: %d rows %v", len(rows), err)
	}
	return rows
}
