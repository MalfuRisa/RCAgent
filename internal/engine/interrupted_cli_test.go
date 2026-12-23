package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func TestInterruptedReceiptAcrossProcessRestart(t *testing.T) {
	binary := os.Getenv("RCAGENT_RELIABILITY_CLI")
	if binary == "" {
		t.Skip("set RCAGENT_RELIABILITY_CLI to the built rcagent binary")
	}
	for _, scenario := range []string{"resume", "bad_hash"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			testInterruptedCLI(t, binary, scenario)
		})
	}
}

type interruptedFixture struct {
	a, b        atomic.Int32
	planCalls   atomic.Int32
	sawHint     atomic.Bool
	bStarted    chan struct{}
	bEnded      chan struct{}
	stop        chan struct{}
	resumedPlan chan contract.Object
}

func (f *interruptedFixture) mcp(ctx context.Context, name string, args contract.Object) (json.RawMessage, error) {
	switch args["server"] {
	case "frontend":
		f.a.Add(1)
	case "operator":
		if f.b.Add(1) == 1 {
			close(f.bStarted)
			select {
			case <-ctx.Done():
				close(f.bEnded)
				return nil, ctx.Err()
			case <-f.stop:
				return nil, errors.New("fixture stopped")
			}
		}
	default:
		return nil, errors.New("unexpected fixture target")
	}
	return sampleReply(name, args)
}

func (f *interruptedFixture) model(w http.ResponseWriter, r *http.Request) {
	var req llm.Request
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.ToolChoice == "none" {
		writeModelReply(w, textResponse("已按照本轮核对结果交付。"))
		return
	}
	switch req.Messages[0].Content {
	case plannerRules:
		if f.planCalls.Add(1) == 2 {
			var progress contract.Object
			_ = contract.Decode([]byte(req.Messages[len(req.Messages)-1].Content), &progress)
			f.resumedPlan <- progress
		}
		writeModelReply(w, llm.Response{Calls: []llm.Call{dispatchPaths("parallel", "frontend", "operator")}})
	case workerRules:
		writeModelReply(w, llm.Response{Calls: []llm.Call{curveCall("frontend"), curveCall("operator")}})
	default:
		if strings.Contains(req.Messages[1].Content, "interrupted_intent") {
			f.sawHint.Store(true)
		}
		writeModelReply(w, textResponse(pathIntent()))
	}
}

func testInterruptedCLI(t *testing.T, binary, scenario string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root := reliabilityWorkspace(t, "crash-"+scenario)
	f := &interruptedFixture{bStarted: make(chan struct{}), bEnded: make(chan struct{}),
		stop: make(chan struct{}), resumedPlan: make(chan contract.Object, 1)}
	mcpServer := reliabilityMCP(t, f.mcp)
	defer close(f.stop)
	modelServer := httptest.NewServer(http.HandlerFunc(f.model))
	defer modelServer.Close()
	env := reliabilityCLIEnv(root, modelServer.URL, mcpServer.URL)
	oldInput := temporal("查 client 到 frontend 和 operator 的分钟峰值")
	oldInput["message_id"] = "interrupted-message"
	old, wait := launchReliabilityCLI(t, ctx, binary, root, "interrupted", oldInput, env)
	awaitFixture(t, ctx, f.bStarted, "query B dispatch")
	db, err := sql.Open("sqlite", filepath.Join(root, "workspace.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	committed := waitCommittedSource(t, ctx, db)
	assertCommittedOriginal(t, db, committed)
	if err = old.Process.Kill(); err != nil {
		t.Fatalf("forcing old CLI process to exit: %v", err)
	}
	if err = <-wait; err == nil {
		t.Fatal("the forced process exit was reported as successful")
	}
	awaitFixture(t, ctx, f.bEnded, "interrupted query B disconnect")
	assertUndelivered(t, db, root, committed.runID)
	lease := waitRealLease(t, ctx, db, committed.runID)

	next := contract.Input{"incident_text": "继续", "incident_id": committed.incidentID, "message_id": "new-message"}
	if scenario == "bad_hash" {
		if _, err = db.ExecContext(ctx, "UPDATE run_source_bodies SET body=? WHERE run_id=? AND source_id=?",
			[]byte(`{"tampered":true}`), committed.runID, committed.sourceID); err != nil {
			t.Fatal(err)
		}
		next = continuedExplicitScope(oldInput, committed.incidentID)
	}
	_, completed := launchReliabilityCLI(t, ctx, binary, root, "resumed", next, env)
	if err = <-completed; err != nil {
		out, _ := os.ReadFile(filepath.Join(root, "resumed.log"))
		t.Fatalf("new CLI failed: %v\n%s", err, out)
	}
	delivery := loadRestartDelivery(t, root)
	verifyRestart(t, ctx, db, f, committed, delivery, scenario)
	t.Logf("A=%d B=%d across both processes; new run outbound=%d, elapsed=%.3fs; lease wait=%s; old source=%s; old run=%s; report=%s",
		f.a.Load(), f.b.Load(), delivery.Report.Counts.MCPCalls, delivery.Report.Elapsed, lease, committed.sourceID, committed.runID, delivery.Root)
}

func continuedExplicitScope(original contract.Input, incident string) contract.Input {
	return contract.Input{"incident_id": incident, "message_id": "new-message", "incident_text": original.Question(),
		"target_resource": original["target_resource"], "query_window": original["query_window"]}
}

func reliabilityCLIEnv(workspace, model, mcp string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		key = strings.ToUpper(key)
		if !strings.HasPrefix(key, "RCAGENT_") && key != "OPENAI_API_KEY" {
			env = append(env, entry)
		}
	}
	return append(env, "RCAGENT_WORKSPACE_ROOT="+workspace, "RCAGENT_MCP_PROFILE=business",
		"RCAGENT_BUSINESS_MCP_URL="+mcp, "RCAGENT_LLM_BASE_URL="+model, "RCAGENT_LLM_MODEL=local-scripted-fixture")
}

func launchReliabilityCLI(t *testing.T, ctx context.Context, binary, root, phase string, input contract.Input, env []string) (*exec.Cmd, <-chan error) {
	t.Helper()
	path := filepath.Join(root, phase+"-input.json")
	if err := archive.WriteJSON(path, input, archive.NewRedactor()); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(root, phase+".log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, filepath.Join(root, phase), path)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = root, env, log, log
	if err = cmd.Start(); err != nil {
		log.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		log.Close()
		done <- err
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd, done
}

func awaitFixture(t *testing.T, ctx context.Context, ch <-chan struct{}, event string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %s", event, ctx.Err())
	}
}

type testCommit struct {
	runID, incidentID, sourceID string
	meta                        archive.Meta
}

func waitCommittedSource(t *testing.T, ctx context.Context, db *sql.DB) testCommit {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var item testCommit
		var raw string
		err := db.QueryRowContext(ctx, `SELECT t.run_id,t.incident_id,r.source_id,r.metadata
			FROM incident_turns t JOIN incident_source_receipts r ON r.run_id=t.run_id WHERE t.seq=1`).
			Scan(&item.runID, &item.incidentID, &item.sourceID, &raw)
		if err == nil {
			if err = contract.Decode([]byte(raw), &item.meta); err != nil {
				t.Fatal(err)
			}
			return item
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for independent A commit: %v", err)
		case <-tick.C:
		}
	}
}

func assertCommittedOriginal(t *testing.T, db *sql.DB, committed testCommit) {
	t.Helper()
	var body []byte
	err := db.QueryRow("SELECT body FROM run_source_bodies WHERE run_id=? AND source_id=?", committed.runID, committed.sourceID).Scan(&body)
	if err != nil || archive.Hash(body) != committed.meta.Hash ||
		committed.meta.ID != committed.sourceID || committed.meta.Arguments["server"] != "frontend" {
		t.Fatalf("committed A did not have its complete original: %+v %v", committed, err)
	}
}

func assertUndelivered(t *testing.T, db *sql.DB, root, oldRun string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, "interrupted", "result.json")); !os.IsNotExist(err) {
		t.Fatalf("old CLI produced a delivery: %v", err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM incident_source_receipts WHERE run_id=?", oldRun).Scan(&count); err != nil || count != 1 {
		t.Fatalf("old run receipts=%d, err=%v", count, err)
	}
}

func waitRealLease(t *testing.T, ctx context.Context, db *sql.DB, id string) time.Duration {
	t.Helper()
	var until float64
	if err := db.QueryRowContext(ctx, "SELECT lease_until FROM incident_turns WHERE run_id=?", id).Scan(&until); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	expires := time.Unix(0, int64(until*1e9)).Add(30 * time.Millisecond)
	// SQLite stores a wall-clock expiry. Recheck it if the clock moved while
	// the monotonic timer was running.
	for remaining := time.Until(expires); remaining > 0; remaining = time.Until(expires) {
		timer := time.NewTimer(remaining)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			t.Fatalf("waiting for original lease: %s", ctx.Err())
		}
	}
	return time.Since(start)
}

func loadRestartDelivery(t *testing.T, root string) Delivery {
	t.Helper()
	path := filepath.Join(root, "resumed", "result.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d Delivery
	if err = contract.Decode(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func verifyRestart(t *testing.T, ctx context.Context, db *sql.DB, f *interruptedFixture, old testCommit, d Delivery, scenario string) {
	t.Helper()
	var status string
	if err := db.QueryRowContext(ctx, "SELECT status FROM incident_turns WHERE run_id=?", old.runID).Scan(&status); err != nil || status != "interrupted" {
		t.Fatalf("old run status=%s err=%v", status, err)
	}
	if d.IncidentID != old.incidentID || d.RunID == old.runID || d.MessageID != "new-message" || d.Report.TurnSeq != 2 ||
		d.Report.AnswerStatus != "completed" || len(d.Report.VerifiedEvidenceCards) != 2 {
		t.Fatalf("new run failed to deliver A and B: %s", d.Report.Body)
	}
	originalA := ""
	for _, card := range d.Report.VerifiedEvidenceCards {
		assertCommittedCard(t, db, d.RunID, card, append(d.Report.Sources, d.Report.Historical...))
		if card.Server == "frontend" {
			originalA = card.SourceID
		}
	}
	events, err := os.ReadFile(filepath.Join(d.Root, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	switch scenario {
	case "resume":
		verifyReusedSource(t, f, d, old, originalA, events)
	case "bad_hash":
		if originalA == old.sourceID || len(d.Report.Historical) != 0 || f.a.Load() != 2 || f.b.Load() != 2 ||
			d.Report.Counts.MCPCalls != 2 || !strings.Contains(string(events), `"reason":"hash_mismatch"`) {
			t.Fatalf("bad candidate entered the delivered evidence: A=%s B calls=%d report=%s", originalA, f.b.Load(), d.Report.Body)
		}
	}
}

func assertCommittedCard(t *testing.T, db *sql.DB, currentRun string, card archive.EvidenceCard, sources []archive.Meta) {
	t.Helper()
	for _, source := range sources {
		if source.ID != card.SourceID {
			continue
		}
		var raw []byte
		var err error
		if source.RawPath != "" {
			raw, err = os.ReadFile(source.RawPath)
		} else if source.StorageVersion >= memory.SourceStorageVersion {
			runID := contract.String(source.Origin["run_id"])
			if runID == "" {
				runID = currentRun
			}
			err = db.QueryRow("SELECT body FROM run_source_bodies WHERE run_id=? AND source_id=?", runID, source.ID).Scan(&raw)
		} else {
			t.Fatalf("legacy source %s missing raw_path", source.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		value, err := archive.Pointer(raw, card.Pointer)
		if err != nil || archive.Hash(raw) != source.Hash || string(value) != fmt.Sprint(card.Value) {
			t.Fatalf("original evidence does not match card %+v: %s, %v", card, value, err)
		}
		return
	}
	t.Fatalf("original %s not included in the report", card.SourceID)
}

func verifyReusedSource(t *testing.T, f *interruptedFixture, d Delivery, old testCommit, originalA string, events []byte) {
	t.Helper()
	if originalA != old.sourceID || f.a.Load() != 1 || f.b.Load() != 2 || d.Report.Counts.MCPCalls != 1 ||
		!f.sawHint.Load() || !strings.Contains(d.Report.Body, old.runID) ||
		!strings.Contains(string(events), "interrupted_query_reused") {
		t.Fatalf("A was not reused or outbound was miscounted: A=%s, calls=%d/%d, %s", originalA, f.a.Load(), f.b.Load(), d.Report.Body)
	}
	select {
	case progress := <-f.resumedPlan:
		missing := contract.Strings(progress["missing"])
		if len(missing) != 1 || !strings.Contains(missing[0], "operator") {
			t.Fatalf("planner did not receive only the B gap: %v", missing)
		}
	default:
		t.Fatal("no resumed planner progress was received")
	}
}
