package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

func TestContextOverflowThroughHTTP(t *testing.T) {
	for _, name := range []string{"recovered", "rejected_again", "fixed_prefix"} {
		t.Run(name, func(t *testing.T) {
			work := reliabilityWorkspace(t, "context-"+name)
			var a, b atomic.Int32
			mcpServer := reliabilityMCP(t, func(_ context.Context, name string, args contract.Object) (json.RawMessage, error) {
				if args["server"] == "frontend" {
					a.Add(1)
				} else {
					b.Add(1)
				}
				return largeCurve(name, args)
			})
			var model contextFixture
			model.mode = name
			modelServer := httptest.NewServer(http.HandlerFunc(model.serve))
			defer modelServer.Close()
			svc := reliabilityService(t, work, modelServer.URL, mcpServer.URL)
			d := doTurn(t, svc, temporal("查 client 到 frontend 和 operator 的分钟峰值"))
			result := d.Report
			if name == "fixed_prefix" {
				if model.planner.Load() != 1 || model.summary.Load() != 0 || a.Load() != 0 || b.Load() != 0 || result.AnswerStatus != "partial" ||
					!strings.Contains(result.Body, "上下文上限") {
					t.Fatalf("unshrinkable request: %+v", result)
				}
				t.Logf("no shrink and no resend, artifact=%s", d.Root)
				return
			}
			model.mu.Lock()
			large, small := model.requests[0], model.requests[1]
			model.mu.Unlock()
			if model.planner.Load() != 3 || len(small) == 0 || len(small) >= len(large) {
				t.Fatalf("expected a single smaller retry; sends=%d sizes=%d -> %d", model.planner.Load(), len(large), len(small))
			}
			if len(result.Sources) == 0 {
				t.Fatalf("settled evidence was lost: %s", result.Body)
			}
			verifyRetryWire(t, large, small, result.Sources[0].ID)
			wantB := int32(0)
			if name == "recovered" {
				wantB = 1
				if model.summary.Load() != 0 || result.AnswerStatus != "completed" || len(result.VerifiedEvidenceCards) != 2 ||
					!strings.Contains(result.Body, "模型成稿完成") {
					t.Fatalf("unexpected recovered delivery: %s", result.Body)
				}
			} else if model.summary.Load() != 1 || result.AnswerStatus != "partial" || len(result.VerifiedEvidenceCards) != 1 ||
				!strings.Contains(result.Body, "上下文上限") || !strings.Contains(result.Body, "operator") {
				t.Fatalf("missing verified partial delivery: %s", result.Body)
			}
			if a.Load() != 1 || b.Load() != wantB || result.Counts.BusinessCalls != int(1+wantB) {
				t.Fatalf("tool dispatches A=%d B=%d counts=%+v", a.Load(), b.Load(), result.Counts)
			}
			for _, card := range result.VerifiedEvidenceCards {
				assertOriginalCard(t, card, result.Sources)
			}
			t.Logf("wire bytes %d -> %d; backend A=%d B=%d; artifact=%s", len(large), len(small), a.Load(), b.Load(), d.Root)
		})
	}
}

type contextFixture struct {
	mode     string
	planner  atomic.Int32
	summary  atomic.Int32
	mu       sync.Mutex
	requests [2][]byte
}

func (f *contextFixture) serve(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	var request llm.Request
	if err != nil || contract.Decode(raw, &request) != nil || len(request.Messages) < 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if request.ToolChoice == "none" {
		writeModelReply(w, textResponse("模型成稿完成。"))
		return
	}
	if strings.HasPrefix(request.Messages[0].Content, "压缩已结算消息") {
		f.summary.Add(1)
		writeModelReply(w, textResponse(strings.Repeat("仍然太长", 2500)))
		return
	}
	switch request.Messages[0].Content {
	case plannerRules:
		f.plan(w, raw)
	case workerRules:
		var task struct{ Assignment TaskSpec }
		_ = contract.Decode([]byte(request.Messages[1].Content), &task)
		if len(task.Assignment.Servers) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeModelReply(w, llm.Response{Calls: []llm.Call{curveCall(task.Assignment.Servers[0])}})
	default:
		writeModelReply(w, textResponse(pathIntent()))
	}
}

func (f *contextFixture) plan(w http.ResponseWriter, raw []byte) {
	round := f.planner.Add(1)
	if round == 2 || round == 3 {
		f.mu.Lock()
		f.requests[round-2] = raw
		f.mu.Unlock()
	}
	if f.mode == "fixed_prefix" || round == 2 || (round == 3 && f.mode == "rejected_again") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"input rejected"}}`)
		return
	}
	server := "frontend"
	if round == 3 {
		server = "operator"
	}
	writeModelReply(w, llm.Response{Calls: []llm.Call{dispatchPaths("dispatch_"+server, server)}})
}

func verifyRetryWire(t *testing.T, original, retry []byte, sourceID string) {
	t.Helper()
	var before, after llm.Request
	if contract.Decode(original, &before) != nil || contract.Decode(retry, &after) != nil ||
		len(after.Messages) != len(before.Messages)+1 || len(before.Messages) < 2 || after.Messages[0].Content != before.Messages[0].Content ||
		after.Messages[1].Content != before.Messages[1].Content || after.Model != before.Model ||
		after.ToolChoice != before.ToolChoice || !equalToolDefinitions(before.Tools, after.Tools) {
		t.Fatal("retry changed the fixed role, target, or tool contract")
	}
	var table contract.Object
	if contract.Decode([]byte(after.Messages[2].Content), &table) != nil || table["kind"] != "程序核实事实表" || len(contract.List(table["verified_facts"])) == 0 || !bytes.Contains([]byte(after.Messages[2].Content), []byte(sourceID)) {
		t.Fatal("missing verified facts in overflow retry")
	}
	after.Messages = append(after.Messages[:2], after.Messages[3:]...)
	for i, message := range after.Messages {
		if message.Role != before.Messages[i].Role || message.ToolCallID != before.Messages[i].ToolCallID ||
			(len(message.Calls) > 0 && message.Calls[0] != before.Messages[i].Calls[0]) {
			t.Fatal("retry changed a settled tool pair")
		}
	}
	if !bytes.Contains(retry, []byte(sourceID)) || !bytes.Contains(retry, []byte("excerpt_archived")) ||
		!bytes.Contains(retry, []byte("missing")) || bytes.Contains(retry, []byte("BULKY_CONTEXT_FIXTURE")) {
		t.Fatal("retry dropped the evidence reference or retained the bulk excerpt")
	}
}

func equalToolDefinitions(a, b []llm.Tool) bool {
	u, _ := contract.JSON(a)
	v, _ := contract.JSON(b)
	return bytes.Equal(u, v)
}

func TestContextRecoveryUsesStrongSummary(t *testing.T) {
	for _, tc := range []struct {
		name       string
		localRetry bool
		budget     time.Duration
		want       []llm.Tier
	}{
		{"no_local_reduction", false, 12 * time.Second, []llm.Tier{llm.Fast, llm.Strong, llm.Fast}},
		{"local_retry_overflows", true, 12 * time.Second, []llm.Tier{llm.Fast, llm.Fast, llm.Strong, llm.Fast}},
		{"insufficient_stage_time", false, 3 * time.Second, []llm.Tier{llm.Fast}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := archive.Open(t.TempDir(), archive.Event{}, archive.NewRedactor(), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Journal.Close() })
			source, err := a.Store(archive.Meta{Status: "ok"}, json.RawMessage(`{"metric":{"p95":101}}`))
			if err != nil {
				t.Fatal(err)
			}
			const gap, pointer = "补查 B 的同分钟请求量", "/metric/p95"
			const progress = `{"missing":["补查 operator 峰值"],"stage":"plan"}`
			const bulk = "VERBOSE_SETTLED_DISCUSSION"
			receipt := contract.Object{"source_id": source.ID, "pointer": pointer, "pending": []string{gap}}
			if tc.localRetry {
				receipt["preview"] = strings.Repeat("ARCHIVED_EXCERPT", 160)
			}
			content, _ := contract.JSON(receipt)
			stack := llm.NewStack(plannerRules, "查指定时间窗内的路径", plannerTools())
			call := dispatchPaths("dispatch_frontend", "frontend")
			settled := llm.Response{Text: strings.Repeat(bulk, 96), Calls: []llm.Call{call}}
			if err := stack.Append(settled, []llm.Message{{Role: "tool", ToolCallID: call.ID, Content: string(content)}}); err != nil {
				t.Fatal(err)
			}
			stack.Follow("保留已结算查询，接下来查 B。")

			ctx, cancel := context.WithTimeout(context.Background(), tc.budget)
			defer cancel()
			phaseEnd, _ := ctx.Deadline()
			cfg := config.Config{Fast: config.Model{Name: "role-model"}, Strong: config.Model{Name: "summary-model"}, OutputReserve: 128}
			var tiers []llm.Tier
			var sizes []llm.RequestSize
			var retry llm.Request
			summaryCalled := false
			model := scriptedModel(func(callCtx context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
				tiers = append(tiers, tier)
				if req.Purpose == "compaction" {
					deadline, ok := callCtx.Deadline()
					if tier != llm.Strong || !ok || !deadline.Before(phaseEnd) || strings.Contains(req.Messages[1].Content, "ARCHIVED_EXCERPT") {
						t.Fatal("expected a stage-bounded Strong summary on the current view")
					}
					summaryCalled = true
					return llm.Response{Text: "A 的查询已结算。"}, nil
				}
				size, err := llm.EstimateRequest(cfg.Fast, req, cfg.OutputReserve)
				if err != nil {
					t.Fatal(err)
				}
				sizes = append(sizes, size)
				if !summaryCalled {
					return llm.Response{}, &llm.ProviderError{Code: "context_length_exceeded", Message: "fixture overflow"}
				}
				retry = req
				return llm.Response{Text: "继续取证"}, nil
			})
			r := investigation{service: &Service{Config: cfg, model: model}, archive: a, evidence: ctx}
			original := stack.Request("planner", progress, true)
			answer, err := r.completeEvidenceStep(r.evidence, llm.Fast, stack, "planner", progress, "", "partial.md")
			if !slices.Equal(tiers, tc.want) {
				t.Fatalf("model calls %v, want %v", tiers, tc.want)
			}
			if len(tc.want) == 1 {
				if !llm.IsInputOverflow(err) || !r.contextExhausted.Load() || r.contextRecoveries.Load() != 0 {
					t.Fatalf("expected original overflow without a recovery admission: %v", err)
				}
				return
			}
			if err != nil || answer.Text != "继续取证" || r.contextExhausted.Load() || r.contextRecoveries.Load() != 1 {
				t.Fatalf("Strong recovery failed: %v, %+v, admissions=%d", err, answer, r.contextRecoveries.Load())
			}
			for i := 1; i < len(sizes); i++ {
				if !sizes[i].SmallerThan(sizes[i-1]) {
					t.Fatalf("resend did not shrink the previous wire request: %v", sizes)
				}
			}
			if len(retry.Messages) != 4 || retry.Messages[0].Content != original.Messages[0].Content ||
				retry.Messages[1].Content != original.Messages[1].Content || retry.Messages[3].Content != progress ||
				retry.ToolChoice != original.ToolChoice || !equalToolDefinitions(retry.Tools, original.Tools) {
				t.Fatal("summary retry changed the fixed role, target, progress, or tool contract")
			}
			card := retry.Messages[2].Content
			if strings.Contains(card, bulk) || !strings.Contains(card, source.ID) || !strings.Contains(card, pointer) || !strings.Contains(card, gap) {
				t.Fatalf("summary projection omitted the real source, pointer, or pending check: %s", card)
			}
			t.Logf("role request sizes: %v, model tiers: %v", sizes, tiers)
		})
	}
}

func TestConcurrentContextRecoveryLimit(t *testing.T) {
	var r investigation
	var admitted atomic.Int32
	var workers sync.WaitGroup
	for i := 0; i < 12; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if r.claimContextRecovery() {
				admitted.Add(1)
			}
		}()
	}
	workers.Wait()
	if admitted.Load() != 2 || r.contextRecoveries.Load() != 2 {
		t.Fatalf("recovery budget exceeded: %d / %d", admitted.Load(), r.contextRecoveries.Load())
	}
}

func pathIntent() intent.Card {
	return intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend", "operator"},
		Metrics: []string{primary}, Granularity: "minute", WindowAction: "inherit", RequiredChecks: []string{"peak"}}
}

func dispatchPaths(id string, servers ...string) llm.Call {
	return toolCall(id, "dispatch_business", contract.Object{"question": "读取已确认路径的分钟峰值",
		"tools": []string{"insights_metric_history"}, "servers": servers})
}

func largeCurve(name string, args contract.Object) (json.RawMessage, error) {
	raw, err := sampleReply(name, args)
	if err != nil {
		return nil, err
	}
	var receipt contract.Object
	if err = contract.Decode(raw, &receipt); err != nil {
		return nil, err
	}
	data := contract.Map(contract.Map(receipt["structuredContent"])["data"])
	metric := contract.Map(contract.List(data["metrics"])[0])
	contract.Map(metric["stats"])["preview_label"] = strings.Repeat("BULKY_CONTEXT_FIXTURE", 170)
	return contract.JSON(receipt)
}

func writeModelReply(w http.ResponseWriter, out llm.Response) {
	w.Header().Set("Content-Type", "text/event-stream")
	delta := contract.Object{"content": out.Text}
	reason := "stop"
	if len(out.Calls) > 0 {
		calls := []contract.Object{}
		for i, call := range out.Calls {
			calls = append(calls, contract.Object{"index": i, "id": call.ID, "type": call.Type, "function": call.Function})
		}
		delta["tool_calls"] = calls
		reason = "tool_calls"
	}
	frame, _ := contract.JSON(contract.Object{"choices": []contract.Object{{"index": 0, "delta": delta, "finish_reason": reason}}})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
}

type fixtureCall func(context.Context, string, contract.Object) (json.RawMessage, error)

func reliabilityMCP(t *testing.T, call fixtureCall) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			ID     json.RawMessage
			Method string
			Params contract.Object
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body) // Let the fixture observe an HTTP disconnect during the query.
		var result any
		switch input.Method {
		case "initialize":
			result = contract.Object{"protocolVersion": "2025-06-18", "serverInfo": contract.Object{"name": "local-recorded-fixture", "version": "1"}}
		case "tools/list":
			tools, _ := (&fixtureMCP{}).Open(r.Context())
			result = contract.Object{"tools": tools}
		case "tools/call":
			value, err := call(r.Context(), contract.String(input.Params["name"]), contract.Map(input.Params["arguments"]))
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			result = value
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(contract.Object{"jsonrpc": "2.0", "id": input.ID, "result": result})
	}))
	t.Cleanup(s.Close)
	return s
}

func reliabilityWorkspace(t *testing.T, tag string) string {
	t.Helper()
	parent := os.Getenv("RCAGENT_RELIABILITY_ARTIFACTS")
	if parent == "" {
		return t.TempDir()
	}
	root, err := filepath.Abs(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, tag+"-")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func reliabilityService(t *testing.T, root, modelURL, mcpURL string) *Service {
	t.Helper()
	settings := map[string]string{"RCAGENT_MCP_PROFILE": "business", "RCAGENT_BUSINESS_MCP_URL": mcpURL,
		"RCAGENT_WORKSPACE_ROOT": root, "RCAGENT_LLM_BASE_URL": modelURL, "RCAGENT_LLM_MODEL": "local-scripted-fixture",
		"RCAGENT_MODEL_OUTPUT_RESERVE_TOKENS": "256"}
	cfg, err := config.From(func(k string) string { return settings[k] })
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func assertOriginalCard(t *testing.T, card archive.EvidenceCard, sources []archive.Meta) {
	t.Helper()
	for _, source := range sources {
		if source.ID != card.SourceID {
			continue
		}
		raw, err := os.ReadFile(source.RawPath)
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
