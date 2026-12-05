package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

func TestWorkerUpgradesAfterTwoRejectedBatches(t *testing.T) {
	remote := &fixtureMCP{}
	var calls []llm.Tier
	model := func(_ context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			return textResponse(intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend"}, Metrics: []string{primary},
				Granularity: "minute", RequiredChecks: []string{"peak"}, WindowAction: "inherit"}), nil
		case "planner":
			return llm.Response{Calls: []llm.Call{toolCall("dispatch", "dispatch_business", contract.Object{"question": "读取峰值", "tools": []string{"insights_metric_history"}})}}, nil
		case "worker":
			calls = append(calls, tier)
			if tier == llm.Fast {
				return llm.Response{Calls: []llm.Call{toolCall("bad", "insights_metric_history", contract.Object{"server": "not-authorized"})}}, nil
			}
			if len(req.Messages) != 3 {
				t.Error("strong worker inherited stale fast exchanges")
			}
			return llm.Response{Calls: []llm.Call{curveCall("frontend")}}, nil
		case "draft":
			return textResponse("查到峰值。"), nil
		default:
			return llm.Response{}, fmt.Errorf("unexpected %s", req.Purpose)
		}
	}
	d := doTurn(t, fixtureService(t, remote, model, 0), temporal("查 client 到 frontend 的峰值"))
	if !slices.Equal(calls, []llm.Tier{llm.Fast, llm.Fast, llm.Strong}) || d.Report.Counts.Rejections != 2 || remote.calls.Load() != 1 {
		t.Fatalf("calls %v counts %+v", calls, d.Report.Counts)
	}
}
func TestEvidenceDeadlineRetainsVerifiedCardAndStreamedDraft(t *testing.T) {
	remote := &fixtureMCP{remote: func(ctx context.Context, tool string, args contract.Object) (json.RawMessage, error) {
		if args["server"] == "operator" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return sampleReply(tool, args)
	}}
	model := func(ctx context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			return textResponse(intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend", "operator"},
				Metrics: []string{primary}, Granularity: "minute", RequiredChecks: []string{"peak"}, WindowAction: "inherit"}), nil
		case "planner":
			return llm.Response{Calls: []llm.Call{toolCall("dispatch", "dispatch_business", contract.Object{"question": "读取两个峰值", "tools": []string{"insights_metric_history"}})}}, nil
		case "worker":
			return llm.Response{Calls: []llm.Call{curveCall("frontend"), curveCall("operator")}}, nil
		case "draft":
			<-ctx.Done()
			return textResponse("已收到的半截草稿。"), ctx.Err()
		default:
			return llm.Response{}, fmt.Errorf("unexpected %s", req.Purpose)
		}
	}
	d := doTurn(t, fixtureService(t, remote, model, 2*time.Second), temporal("查 client 到 frontend 与 operator 的峰值"))
	r := d.Report
	if r.ExecutionStatus != "timeout" || r.AnswerStatus != "partial" || len(r.VerifiedEvidenceCards) != 1 || r.VerifiedEvidenceCards[0].Server != "frontend" {
		t.Fatalf("report %s %+v", r.Body, r)
	}
	for filename, want := range map[string]string{"draft.md": "已收到的半截草稿。", "events.jsonl": "\"type\":\"evidence_phase_expired\"", "report.md": "核实数据卡片"} {
		data, err := os.ReadFile(filepath.Join(d.Root, filename))
		if err != nil || !strings.Contains(string(data), want) {
			t.Fatalf("file %s %v", filename, err)
		}
	}
	budget := newBudget(context.Background(), time.Now(), 300*time.Second, nil)
	defer budget.Close()
	evidence, _ := budget.evidence.Deadline()
	draft, _ := budget.write.Deadline()
	total, _ := budget.total.Deadline()
	if total.Sub(evidence) != 100*time.Second || draft.Sub(evidence) != 70*time.Second {
		t.Fatalf("phase split %v %v %v", evidence, draft, total)
	}
}

// This uses the production HTTP transport so the archived state is checked
// against the query and cancellation that actually reached the mock.
func TestHTTPQueryCancellationIsArchivedAndDraftStartsOnTime(t *testing.T) {
	for _, userCancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("user_cancel=%t", userCancel), func(t *testing.T) {
			gotQuery := make(chan string, 1)
			queryStarted := make(chan struct{})
			originalClosed := make(chan struct{})
			notice := make(chan contract.Object, 1)
			handlerStop := make(chan struct{})
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     int64
					Method string
					Params contract.Object
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				send := func(result any) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(contract.Object{"id": req.ID, "result": result})
				}
				switch req.Method {
				case "initialize":
					send(contract.Object{"protocolVersion": "2025-06-18"})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/list":
					tools, _ := (&fixtureMCP{}).Open(r.Context())
					send(contract.Object{"tools": tools})
				case "tools/call":
					header := r.Header.Get("X-Query-Id")
					gotQuery <- header
					close(queryStarted)
					select {
					case <-r.Context().Done():
						close(originalClosed)
					case <-time.After(30 * time.Second):
						t.Error("mock spent the full 30-second query")
					case <-handlerStop:
					}
				case "notifications/cancelled":
					req.Params["query_id"] = r.Header.Get("X-Query-Id")
					notice <- req.Params
					w.WriteHeader(http.StatusAccepted)
				}
			}))
			defer mock.Close()
			defer close(handlerStop)

			draftAt := time.Time{}
			model := scriptedModel(func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
				switch req.Purpose {
				case "intent":
					return textResponse(intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend"}, Metrics: []string{primary},
						Granularity: "minute", RequiredChecks: []string{"peak"}, WindowAction: "inherit"}), nil
				case "planner":
					return llm.Response{Calls: []llm.Call{toolCall("dispatch", "dispatch_business", contract.Object{"question": "获取分钟曲线", "tools": []string{"insights_metric_history"}})}}, nil
				case "worker":
					return llm.Response{Calls: []llm.Call{curveCall("frontend")}}, nil
				case "draft":
					draftAt = time.Now()
					return textResponse("已按现有证据收尾。"), nil
				default:
					return llm.Response{}, fmt.Errorf("unexpected %s", req.Purpose)
				}
			})
			cfg, err := config.From(func(key string) string {
				switch key {
				case "RCAGENT_MCP_PROFILE":
					return "business"
				case "RCAGENT_BUSINESS_MCP_URL":
					return mock.URL
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			cfg.Workspace = t.TempDir()
			svc, err := New(context.Background(), cfg, Options{Model: model, Total: 3 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if userCancel {
				go func() {
					select {
					case <-queryStarted:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			input := temporal("查 client 到 frontend 峰值")
			admission, err := svc.Admit(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			d, err := svc.Execute(ctx, admission, input, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantReason := "cancelled_by_budget", "budget_investigation"
			if userCancel {
				wantStatus, wantReason = "cancelled_by_user", "user_cancelled"
			} else {
				draftDelay := draftAt.Sub(admission.Received)
				if draftDelay < 2*time.Second || draftDelay > 2200*time.Millisecond {
					t.Fatalf("started draft after %s", draftDelay)
				}
				t.Logf("started draft after %s", draftDelay)
			}
			var queryID string
			select {
			case queryID = <-gotQuery:
			default:
				t.Fatal("tool request did not reach the MCP mock")
			}
			select {
			case p := <-notice:
				if p["query_id"] != queryID || p["reason"] != wantReason || p["requestId"] == nil {
					t.Fatalf("notification = %v", p)
				}
			case <-time.After(time.Second):
				t.Fatal("cancellation notification absent")
			}
			select {
			case <-originalClosed:
			case <-time.After(time.Second):
				t.Fatal("mock's original context remained open")
			}
			if len(d.Report.Sources) != 1 || d.Report.Counts.MCPCalls != 1 {
				t.Fatalf("source count = %+v", d.Report.Sources)
			}
			src := d.Report.Sources[0]
			if src.Status != wantStatus || src.QueryID != queryID || src.CancelReason != wantReason {
				t.Fatalf("source metadata = %+v", src)
			}
			raw, err := os.ReadFile(src.RawPath)
			var body contract.Object
			if err != nil || contract.Decode(raw, &body) != nil || body["query_id"] != queryID || body["cancel_reason"] != wantReason || body["status"] != wantStatus {
				t.Fatalf("raw receipt = %s, error = %v", raw, err)
			}
			log, err := os.ReadFile(filepath.Join(d.Root, "events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			matched := false
			for _, line := range strings.Split(string(log), "\n") {
				var event archive.Event
				if contract.Decode([]byte(line), &event) == nil && event.Type == "tool_result" && event.Payload["query_id"] == queryID &&
					event.Payload["cancel_reason"] == wantReason && event.Payload["status"] == wantStatus {
					matched = true
				}
			}
			if !matched {
				t.Fatal("tool_result does not record the cancellation")
			}
		})
	}
}
