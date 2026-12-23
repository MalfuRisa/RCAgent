package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

type barrierMCP struct {
	calls        atomic.Int64
	entered      chan struct{}
	release      chan struct{}
	cancelled    chan struct{}
	cancelSignal atomic.Bool
}

func (m *barrierMCP) Open(context.Context) ([]mcp.Tool, error) {
	return (&fixtureMCP{}).Open(context.Background())
}

func (m *barrierMCP) Call(ctx context.Context, name string, args contract.Object, started func(string)) (json.RawMessage, error) {
	if started != nil {
		started(contract.ID("qry"))
	}
	m.calls.Add(1)
	if m.entered != nil {
		select {
		case m.entered <- struct{}{}:
		default:
		}
	}
	if m.release != nil {
		select {
		case <-m.release:
		case <-ctx.Done():
			m.cancelSignal.Store(true)
			if m.cancelled != nil {
				select {
				case m.cancelled <- struct{}{}:
				default:
				}
			}
			return nil, ctx.Err()
		}
	}
	return sampleReply(name, args)
}

func (m *barrierMCP) Close(context.Context) error { return nil }

func setupFlightInvestigation(t *testing.T, remote mcp.Transport, refresh bool) (*investigation, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := fixtureService(t, nil, scriptedModel(func(context.Context, llm.Tier, llm.Request) (llm.Response, error) {
		return textResponse("ok"), nil
	}), 30*time.Second)
	s.transports = func() map[mcp.Family]mcp.Transport { return map[mcp.Family]mcp.Transport{mcp.Business: remote} }

	ad, err := s.Admit(ctx, temporal("并发查询合并测试"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := archive.Open(t.TempDir(), archive.Event{RunID: ad.RunID}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Journal.Close() })
	mrun := mcp.NewRun("business", testWindow, []string{"*"}, s.transports(), s.tools)
	if err := mrun.Open(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mrun.Close(context.Background()) })

	action := "inherit"
	if refresh {
		action = "refresh"
	}
	r := &investigation{
		service:   s,
		archive:   a,
		admission: ad,
		evidence:  ctx,
		export:    ctx,
		mcp:       mrun,
		card:      intent.Card{Kind: intent.Open, Client: "client", WindowAction: action},
		cache:     map[string]archive.Source{},
	}
	return r, cancel
}

func registerAndPrepare(t *testing.T, r *investigation, taskID, server string, w contract.Window) *mcp.Prepared {
	t.Helper()
	err := r.mcp.Register(mcp.Task{
		ID: taskID, Family: mcp.Business, Role: "worker", Window: w,
		Namespace: "", Dataset: "app-path", Client: "client", Servers: []string{server},
		Tools: []string{"insights_metric_history"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.mcp.Start(taskID); err != nil {
		t.Fatal(err)
	}
	p, err := r.mcp.Prepare(taskID, "insights_metric_history", contract.Object{
		"client": "client", "server": server, "datasetId": "app-path",
		"metrics": []any{primary}, "time": contract.Object{"start": w.Start, "end": w.End},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTwoWorkersReuseSeedCurves(t *testing.T) {
	remote := &fixtureMCP{remote: func(_ context.Context, _ string, args contract.Object) (json.RawMessage, error) {
		return curveWithOptionalRate(args["server"], true, 7)
	}}
	r, cancel := setupFlightInvestigation(t, remote, false)
	defer cancel()
	r.service.workers = make(chan struct{}, 2)
	seed := TaskSpec{ID: "seed", Family: mcp.Business, Client: "client", Dataset: "app-path", Window: testWindow, Servers: []string{"frontend", "operator"}, Mode: "first_result", Tools: []string{"insights_metric_history"}}
	if err := r.mcp.Register(mcp.Task{ID: seed.ID, Role: "worker", Family: seed.Family, Window: testWindow, Dataset: seed.Dataset, Client: seed.Client, Servers: seed.Servers, Tools: seed.Tools}); err != nil {
		t.Fatal(err)
	}
	r.service.model = scriptedModel(func(context.Context, llm.Tier, llm.Request) (llm.Response, error) {
		var calls []llm.Call
		for _, server := range seed.Servers {
			calls = append(calls, toolCall(server, seed.Tools[0], contract.Object{"client": seed.Client, "server": server, "datasetId": seed.Dataset, "time": testWindow, "metrics": []string{primary, "request_rate"}}))
		}
		return llm.Response{Calls: calls}, nil
	})
	run := func(spec TaskSpec) TaskResult {
		ctx, finish := r.beginWorker(spec.ID)
		defer finish()
		return r.worker(ctx, spec)
	}
	first := run(seed)
	if len(first.Sources) != 2 {
		t.Fatalf("seed: %+v", first)
	}
	r.service.model = scriptedModel(func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
		var msg struct {
			Assignment TaskSpec `json:"assignment"`
		}
		if err := contract.Decode([]byte(req.Messages[1].Content), &msg); err != nil {
			return llm.Response{}, err
		}
		var refs []WorkerEvidence
		chart := "0"
		if msg.Assignment.ID == "B" {
			chart = "1"
		}
		for _, id := range msg.Assignment.SourceIDs {
			for _, i := range []string{"2", "3"} {
				refs = append(refs, WorkerEvidence{SourceID: id, Pointer: "/structuredContent/data/charts/" + chart + "/series/0/points/" + i + "/1"})
			}
		}
		return llm.Response{Calls: []llm.Call{toolCall("submit", "submit_answer", contract.Object{"evidence": refs, "findings": []string{"局部比较"}})}}, nil
	})
	out := make(chan TaskResult, 2)
	for _, id := range []string{"A", "B"} {
		spec := seed
		spec.ID, spec.Mode, spec.LocalOnly, spec.Tools = id, "answer", true, nil
		spec.SourceIDs = first.Sources
		metric := primary
		if id == "B" {
			spec.Servers = spec.Servers[:1]
			spec.SourceIDs = first.Sources[:1]
			metric = "request_rate"
		}
		for _, server := range spec.Servers {
			spec.Targets = append(spec.Targets, TargetSpec{Server: server, AnchorServer: "frontend", Granularity: "minute", Metrics: []string{metric}, Window: testWindow, Required: true})
		}
		spec.SharedBrief = buildSharedBrief(spec, r.taskVisibleSources(spec, nil), r.card, r.result)
		go func() { out <- run(spec) }()
	}
	for range 2 {
		v := <-out
		if v.Assessment != "complete" || len(v.Evidence) != 2*len(v.Spec.SourceIDs) || v.Evidence[0].SourceID != first.Sources[0] {
			t.Errorf("reuse failed: %+v", v)
		}
	}
	if remote.calls.Load() != 2 || r.counts.LogicalQueries != 2 || r.counts.RunCacheHits != 0 || r.counts.SingleflightWaits != 0 || r.counts.EvidenceReuseTasks != 2 || len(r.archive.Index()) != 2 {
		t.Fatalf("counts=%+v", r.counts)
	}
}

func TestWorkerCancellationDuringSharedCall(t *testing.T) {
	remote := &barrierMCP{entered: make(chan struct{}, 3), release: make(chan struct{})}
	r, cancel := setupFlightInvestigation(t, remote, false)
	defer cancel()
	r.service.workers = make(chan struct{}, 3)
	r.service.model = scriptedModel(func(context.Context, llm.Tier, llm.Request) (llm.Response, error) {
		return llm.Response{Calls: []llm.Call{toolCall("history", "insights_metric_history", contract.Object{
			"client": "client", "server": "frontend", "datasetId": "app-path", "metrics": []any{primary}, "time": testWindow,
		})}}, nil
	})
	start := func(id string) <-chan TaskResult {
		spec := TaskSpec{ID: id, Family: mcp.Business, Mode: "first_result", Window: testWindow, Client: "client", Servers: []string{"frontend"}, Tools: []string{"insights_metric_history"}}
		if err := r.mcp.Register(mcp.Task{ID: id, Role: "worker", Family: spec.Family, Window: testWindow, Client: spec.Client, Servers: spec.Servers, Dataset: "app-path", Tools: spec.Tools}); err != nil {
			t.Fatal(err)
		}
		out := make(chan TaskResult, 1)
		go func() { ctx, finish := r.beginWorker(id); defer finish(); out <- r.worker(ctx, spec) }()
		return out
	}
	wait := func(ch <-chan TaskResult) TaskResult {
		select {
		case result := <-ch:
			return result
		case <-time.After(4 * time.Second):
			t.Fatal("worker stuck")
			return TaskResult{}
		}
	}
	a := start("A")
	select {
	case <-remote.entered:
	case result := <-a:
		t.Fatalf("A never queried: %+v", result)
	case <-time.After(3 * time.Second):
		t.Fatal("no outbound")
	}
	b, c := start("B"), start("C")
	deadline := time.Now().Add(3 * time.Second)
	for {
		coord := r.coordinator()
		coord.mu.Lock()
		n := 0
		for _, f := range coord.inflight {
			n += len(f.snapshotWaiters())
		}
		coord.mu.Unlock()
		if n == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiters=%d", n)
		}
		time.Sleep(time.Millisecond)
	}
	r.cancelWorker("A")
	if x := wait(a); len(x.Sources) != 0 || x.Status != "interrupted" {
		t.Fatalf("A: %+v", x)
	}
	close(remote.release)
	y, z := wait(b), wait(c)
	if remote.calls.Load() != 1 || remote.cancelSignal.Load() || len(y.Sources) != 1 || len(z.Sources) != 1 || y.Sources[0] != z.Sources[0] {
		t.Fatalf("calls=%d B=%+v C=%+v", remote.calls.Load(), y, z)
	}
}

func TestSingleflightCoalescesWaiterIsolationCacheAndRefresh(t *testing.T) {
	remote := &barrierMCP{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	r, cancel := setupFlightInvestigation(t, remote, false)
	defer cancel()

	pA := registerAndPrepare(t, r, "task_A", "frontend", testWindow)
	pB := registerAndPrepare(t, r, "task_B", "frontend", testWindow)
	pC := registerAndPrepare(t, r, "task_C", "frontend", testWindow)

	ctxA, cancelA := r.beginWorker("task_A")
	defer cancelA()

	var srcA, srcB, srcC archive.Source
	var errA, errB, errC error
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		srcA, errA = r.fetch(ctxA, "task_A", "worker", "insights_metric_history", pA)
	}()

	// Wait until A's outbound MCP call has actually started.
	select {
	case <-remote.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("outbound call A did not start")
	}

	// B and C join while A is in-flight.
	wg.Add(2)
	go func() {
		defer wg.Done()
		srcB, errB = r.fetch(r.evidence, "task_B", "worker", "insights_metric_history", pB)
	}()
	go func() {
		defer wg.Done()
		srcC, errC = r.fetch(r.evidence, "task_C", "worker", "insights_metric_history", pC)
	}()

	// Wait briefly until B and C are registered as waiters before cancelling A.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.coordinator().mu.Lock()
		var nWaiters int
		for _, sf := range r.coordinator().inflight {
			nWaiters += len(sf.snapshotWaiters())
		}
		r.coordinator().mu.Unlock()
		if nWaiters == 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Cancel leader A alone! B and C MUST continue waiting and succeed.
	r.cancelWorker("task_A")
	time.Sleep(30 * time.Millisecond)
	if remote.cancelSignal.Load() {
		t.Fatal("cancelling leader A prematurely cancelled the shared MCP call while B and C waited")
	}
	close(remote.release)
	wg.Wait()

	if !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected A to observe cancellation, got err=%v src=%s", errA, srcA.ID)
	}
	if errB != nil || errC != nil || srcB.ID == "" || srcB.ID != srcC.ID {
		t.Fatalf("B/C failed or got distinct sources: B=(%s,%v) C=(%s,%v)", srcB.ID, errB, srcC.ID, errC)
	}
	// Mutating B's copy must not affect C or the cache.
	srcB.Raw[0] = '['
	if srcC.Raw[0] == '[' {
		t.Fatal("shared slice mutation leaked across waiters")
	}
	if remote.calls.Load() != 1 || len(r.archive.Index()) != 1 {
		t.Fatalf("expected 1 outbound and 1 archived source, got calls=%d sources=%d", remote.calls.Load(), len(r.archive.Index()))
	}

	// D calls same query after completion -> hits run cache (0 new outbound calls).
	pD := registerAndPrepare(t, r, "task_D", "frontend", testWindow)
	srcD, errD := r.fetch(r.evidence, "task_D", "worker", "insights_metric_history", pD)
	if errD != nil || srcD.ID != srcB.ID || remote.calls.Load() != 1 {
		t.Fatalf("expected cache hit for D: id=%s err=%v calls=%d", srcD.ID, errD, remote.calls.Load())
	}

	// Different legitimate window or forced refresh must NOT reuse cached source.
	r.card.WindowAction = "refresh"
	pRefresh := registerAndPrepare(t, r, "task_R", "frontend", testWindow)
	srcR, errR := r.fetch(r.evidence, "task_R", "worker", "insights_metric_history", pRefresh)
	if errR != nil || srcR.ID == srcB.ID || remote.calls.Load() != 2 {
		t.Fatalf("forced refresh reused old cache: id=%s old=%s calls=%d err=%v", srcR.ID, srcB.ID, remote.calls.Load(), errR)
	}

	// Different legitimate time window must NOT reuse cached source (no rounding).
	r.card.WindowAction = "inherit"
	narrowWindow := contract.Window{Start: testWindow.Start + 60, End: testWindow.End}
	pNarrow := registerAndPrepare(t, r, "task_N", "frontend", narrowWindow)
	srcN, errN := r.fetch(r.evidence, "task_N", "worker", "insights_metric_history", pNarrow)
	if errN != nil || srcN.ID == srcB.ID || remote.calls.Load() != 3 {
		t.Fatalf("different window reused old cache: id=%s old=%s calls=%d err=%v", srcN.ID, srcB.ID, remote.calls.Load(), errN)
	}

	if r.counts.LogicalQueries < 5 || r.counts.OutboundQueries != 3 || r.counts.RunCacheHits != 1 || r.counts.SingleflightWaits < 1 || r.counts.PeakToolSlots != 1 {
		t.Fatalf("unexpected concurrency counts: %+v", r.counts)
	}

	// Unauthorized task cannot bypass Prepare to access cache or flight.
	errUnauth := r.mcp.Register(mcp.Task{
		ID: "task_unauth", Family: mcp.Business, Role: "worker", Window: testWindow,
		Dataset: "app-path", Client: "client", Servers: []string{"operator"}, Tools: []string{"insights_metric_history"},
	})
	if errUnauth != nil {
		t.Fatal(errUnauth)
	}
	_ = r.mcp.Start("task_unauth")
	if _, err := r.mcp.Prepare("task_unauth", "insights_metric_history", contract.Object{
		"client": "client", "server": "frontend", "datasetId": "app-path",
		"metrics": []any{primary}, "time": contract.Object{"start": testWindow.Start, "end": testWindow.End},
	}); err == nil {
		t.Fatal("unauthorized caller passed Prepare")
	}
}

func TestSingleflightCancelsWhenLastWaiterExitsAndReleasesSlot(t *testing.T) {
	remote := &barrierMCP{
		entered:   make(chan struct{}, 2),
		release:   make(chan struct{}),
		cancelled: make(chan struct{}, 1),
	}
	r, cancel := setupFlightInvestigation(t, remote, false)
	defer cancel()

	pA := registerAndPrepare(t, r, "task_A", "frontend", testWindow)
	pB := registerAndPrepare(t, r, "task_B", "frontend", testWindow)
	ctxA, cancelA := r.beginWorker("task_A")
	ctxB, cancelB := r.beginWorker("task_B")
	defer cancelA()
	defer cancelB()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = r.fetch(ctxA, "task_A", "worker", "insights_metric_history", pA)
	}()
	select {
	case <-remote.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("outbound call did not start")
	}
	go func() {
		defer wg.Done()
		_, _ = r.fetch(ctxB, "task_B", "worker", "insights_metric_history", pB)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.coordinator().mu.Lock()
		n := 0
		for _, sf := range r.coordinator().inflight {
			n += len(sf.snapshotWaiters())
		}
		r.coordinator().mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	r.cancelWorker("task_A")
	time.Sleep(20 * time.Millisecond)
	if remote.cancelSignal.Load() {
		t.Fatal("cancelled before last waiter left")
	}
	r.cancelWorker("task_B")
	select {
	case <-remote.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("shared query was NOT cancelled when last waiter exited")
	}
	wg.Wait()
	r.flights.wait()

	// Verify tool slot was released cleanly by acquiring a slot immediately.
	rel, err := r.mcp.AcquireSlot(context.Background())
	if err != nil {
		t.Fatalf("slot remained leaked after cancellation: %v", err)
	}
	rel()
}
