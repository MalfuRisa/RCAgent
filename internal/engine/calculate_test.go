package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

type recordedFrontendMCP struct {
	openCalls atomic.Int64
	callCalls atomic.Int64
	raw       json.RawMessage
}

func (m *recordedFrontendMCP) Open(context.Context) ([]mcp.Tool, error) {
	m.openCalls.Add(1)
	return (&fixtureMCP{}).Open(context.Background())
}

func (m *recordedFrontendMCP) Call(_ context.Context, name string, args contract.Object, started func(string)) (json.RawMessage, error) {
	if started != nil {
		started(contract.ID("qry"))
	}
	m.callCalls.Add(1)
	return m.raw, nil
}

func (m *recordedFrontendMCP) Close(context.Context) error { return nil }

func TestCalculatePlannerWorkflowZeroMCPAndWeightedRejection(t *testing.T) {
	rawPath := filepath.Join("..", "testdata", "frontend.json")
	rawFront, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	remote := &recordedFrontendMCP{raw: rawFront}
	recWin := contract.Window{Start: 1795479360, End: 1795482960}

	var frontSourceID string
	var prematureClose atomic.Bool
	var phase atomic.Int32 // 1 = initial seed turn, 2 = 3-step calc follow-up, 3 = negative weighted mean follow-up

	model := func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			switch phase.Load() {
			case 1:
				return textResponse(intent.Card{
					Kind: intent.Temporal, Client: "test-client", Servers: []string{"frontend"},
					Metrics: []string{"server_response_time"}, Dataset: "app-path", Granularity: "minute",
					RequiredChecks: []string{"curve"}, WindowAction: "inherit",
				}), nil
			case 2:
				// Deliberately leave CalculationRequired false in mock model output to verify validate() sets it too.
				return textResponse(intent.Card{
					Kind: intent.Local, Client: "test-client", Servers: []string{"frontend"},
					Metrics: []string{"server_response_time"}, Dataset: "app-path", Granularity: "minute",
					WindowAction: "inherit",
				}), nil
			default:
				return textResponse(intent.Card{
					Kind: intent.Local, Client: "test-client", Servers: []string{"frontend"},
					Metrics: []string{"server_response_time"}, Dataset: "app-path", Granularity: "window",
					WindowAction: "inherit", CalculationRequired: true,
				}), nil
			}
		case "planner":
			last := req.Messages[len(req.Messages)-1].Content
			if phase.Load() == 1 {
				return llm.Response{Calls: []llm.Call{toolCall("seed", "dispatch_business", contract.Object{
					"question": "取 frontend 分钟曲线",
					"tools":    []string{"insights_metric_history"},
					"servers":  []string{"frontend"},
				})}}, nil
			}
			var prog struct {
				Facts        []contract.Object `json:"facts"`
				Calculations []contract.Object `json:"calculations"`
				CalcBlocked  string            `json:"calculation_blocked"`
			}
			_ = contract.Decode([]byte(last), &prog)
			if frontSourceID == "" && len(prog.Facts) > 0 {
				frontSourceID = contract.String(prog.Facts[0]["source_id"])
			}
			if phase.Load() == 2 {
				switch len(prog.Calculations) {
				case 0:
					return llm.Response{Calls: []llm.Call{toolCall("c1", "calculate", contract.Object{
						"operation": "avg",
						"source_id": frontSourceID,
						"metric":    "server_response_time",
						"pointer":   "/structuredContent/data/charts/0/series/0/points",
					})}}, nil
				case 1:
					if !prematureClose.Swap(true) {
						return llm.Response{Calls: []llm.Call{toolCall("early", "close_investigation", contract.Object{"reason": "已算均值"})}}, nil
					}
					return llm.Response{Calls: []llm.Call{toolCall("c2", "calculate", contract.Object{
						"operation": "avg",
						"source_id": frontSourceID,
						"metric":    "server_response_time",
						"pointer":   "/structuredContent/data/charts/0/series/0/points",
						"filter":    contract.Object{"exclude_highest_n": 3},
					})}}, nil
				case 2:
					return llm.Response{Calls: []llm.Call{toolCall("c3", "calculate", contract.Object{
						"operation": "change_pct",
						"current":   contract.Object{"calculation_id": "calc_2"},
						"baseline":  contract.Object{"calculation_id": "calc_1"},
					})}}, nil
				default:
					return llm.Response{Calls: []llm.Call{toolCall("done", "close_investigation", contract.Object{"reason": "完成三步本地计算"})}}, nil
				}
			}
			// Phase 3: negative weighted mean request.
			if prog.CalcBlocked == "" {
				return llm.Response{Calls: []llm.Call{toolCall("w1", "calculate", contract.Object{
					"operation":   "avg",
					"source_id":   frontSourceID,
					"metric":      "server_response_time",
					"weighted_by": "request_count",
				})}}, nil
			}
			return textResponse("当前回执仅含分钟聚合均值，缺少请求权重，无法计算全部请求的加权平均时延。"), nil
		case "worker":
			return llm.Response{Calls: []llm.Call{toolCall("m1", "insights_metric_history", contract.Object{
				"client": "test-client", "server": "frontend", "datasetId": "app-path",
				"metrics": []any{"server_response_time", "percentile95", "percentile99", "request_rate"},
				"time":    recWin,
			})}}, nil
		case "draft":
			if phase.Load() == 2 {
				return textResponse("frontend 全窗 61 个分钟点原均值为 3296.18 µs；剔除最慢三个分钟点后剩余 58 个点均值为 333.24 µs，较原均值下降 -89.89%。"), nil
			}
			return textResponse("当前仅具备分钟聚合曲线，缺少逐请求权重数据，不能将 333.24 µs 或未加权均值替代全部请求的加权平均时延。"), nil
		}
		return textResponse("ok"), nil
	}

	s := fixtureService(t, nil, model, 0)
	s.transports = func() map[mcp.Family]mcp.Transport { return map[mcp.Family]mcp.Transport{mcp.Business: remote} }

	// Turn 1: acquire recorded frontend curve via Worker.
	phase.Store(1)
	d1 := doTurn(t, s, contract.Input{
		"target_resource": "test-client",
		"incident_text":   "查看 test-client 到 frontend 在北京时间 2026-11-24 08:16 至 09:16 的响应时延曲线",
		"query_window":    contract.Object{"start": recWin.Start, "end": recWin.End},
	})
	if len(d1.Report.Sources) == 0 {
		t.Fatalf("turn 1 failed to archive source: status=%s answer=%s limits=%+v tasks=%+v intent=%+v counts=%+v",
			d1.Report.ExecutionStatus, d1.Report.AnswerStatus, d1.Report.Limitations, d1.Report.TaskResults, d1.Report.Intent, d1.Report.Counts)
	}
	incidentID := d1.IncidentID
	frontSourceID = d1.Report.Sources[0].ID

	// Verify calculate is NOT exposed to workers and rejected in Worker scope.
	for _, mode := range []string{"first_result", "answer"} {
		for _, tool := range workerLocalTools(mode) {
			if tool.Function.Name == "calculate" {
				t.Fatalf("calculate must NOT be exposed in workerLocalTools(%q)", mode)
			}
		}
	}
	workerCheckInv := &investigation{}
	if out, ok := workerCheckInv.localScoped("calculate", contract.Object{"operation": "avg"}, archive.NewReadBudget(16000), func(string) bool { return true }); !ok || out["code"] != "scope_denied" {
		t.Fatalf("expected scope_denied for worker calculate call, got ok=%v out=%+v", ok, out)
	}

	// Turn 2: secondary calculation follow-up MUST NOT short-circuit in localReady and MUST run 0 MCP calls.
	remote.openCalls.Store(0)
	remote.callCalls.Store(0)
	phase.Store(2)
	d2 := doTurn(t, s, contract.Input{
		"incident_id":   incidentID,
		"incident_text": "把 frontend 最慢的三个分钟点去掉，剩下的点平均是多少？较原来下降百分之几？",
	})
	if !d2.Report.Intent.CalculationRequired {
		t.Fatal("expected CalculationRequired=true on calculation follow-up")
	}
	if remote.openCalls.Load() != 0 || remote.callCalls.Load() != 0 || d2.Report.Counts.MCPCalls != 0 {
		t.Fatalf("expected 0 MCP open/calls on local calculation follow-up, got open=%d call=%d report=%d",
			remote.openCalls.Load(), remote.callCalls.Load(), d2.Report.Counts.MCPCalls)
	}
	if len(d2.Report.CalculationCards) != 3 {
		t.Fatalf("expected 3 CalculationCards, got %+v (status=%s answer=%s source=%s limits=%+v counts=%+v body=%s)",
			d2.Report.CalculationCards, d2.Report.ExecutionStatus, d2.Report.AnswerStatus, d2.Report.AnswerSource, d2.Report.Limitations, d2.Report.Counts, d2.Report.Body)
	}
	c1, c2, c3 := d2.Report.CalculationCards[0], d2.Report.CalculationCards[1], d2.Report.CalculationCards[2]
	if c1.DisplayValue != "3296.18" || c2.DisplayValue != "333.24" || c3.DisplayValue != "-89.89" {
		t.Fatalf("unexpected calculation card values: c1=%s c2=%s c3=%s", c1.DisplayValue, c2.DisplayValue, c3.DisplayValue)
	}
	if !strings.Contains(d2.Report.Body, "## 计算结果卡片") {
		t.Fatalf("report markdown missing ## 计算结果卡片 section:\n%s", d2.Report.Body)
	}
	// Ensure computed values do NOT leak into VerifiedEvidenceCards (## 核实数据卡片).
	for _, ev := range d2.Report.VerifiedEvidenceCards {
		if strings.Contains(strings.TrimSpace(strings.Join([]string{ev.Metric, ev.Kind}, " ")), "333.24") {
			t.Fatalf("computed average leaked into VerifiedEvidenceCards: %+v", ev)
		}
	}

	// Turn 3: negative weighted average follow-up rejects missing weights cleanly with 0 MCP calls.
	remote.openCalls.Store(0)
	remote.callCalls.Store(0)
	phase.Store(3)
	d3 := doTurn(t, s, contract.Input{
		"incident_id":   incidentID,
		"incident_text": "改成求全部请求的加权平均时延",
	})
	if remote.openCalls.Load() != 0 || remote.callCalls.Load() != 0 || d3.Report.Counts.MCPCalls != 0 {
		t.Fatalf("expected 0 MCP calls on negative weighted-mean check")
	}
	if len(d3.Report.CalculationCards) != 0 {
		t.Fatalf("expected 0 CalculationCards when weighted mean fails, got %+v", d3.Report.CalculationCards)
	}
	if d3.Report.ExecutionStatus != "completed" || d3.Report.EvidenceStatus != "partial" {
		t.Fatalf("expected completed with partial evidence status, got status=%s evidence=%s", d3.Report.ExecutionStatus, d3.Report.EvidenceStatus)
	}
	if !slices.ContainsFunc(d3.Report.Limitations, func(l string) bool { return strings.Contains(l, "权重") }) {
		t.Fatalf("expected missing-weights limitation, got %+v", d3.Report.Limitations)
	}
}
