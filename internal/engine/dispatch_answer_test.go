package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type listPathsMCP struct {
	calls atomic.Int64
	fail  bool
}

func (m *listPathsMCP) Open(context.Context) ([]mcp.Tool, error) {
	return []mcp.Tool{
		{Name: "insights_list_paths", InputSchema: []byte(`{"type":"object","required":["filters","time"]}`)},
		{Name: "insights_metric_history", InputSchema: []byte(`{"type":"object","required":["client","server","metrics","datasetId","time"],"properties":{"server":{"type":"string"},"client":{"type":"string"},"metrics":{"type":"array","items":{"type":"string"}},"datasetId":{"type":"string"},"time":{"type":"object","properties":{"start":{"type":"integer"},"end":{"type":"integer"}}}}}`)},
	}, nil
}

func (m *listPathsMCP) Call(ctx context.Context, name string, args contract.Object, started func(string)) (json.RawMessage, error) {
	if started != nil {
		started(contract.ID("qry"))
	}
	m.calls.Add(1)
	if m.fail {
		return nil, context.DeadlineExceeded
	}
	if name == "insights_list_paths" {
		paths := make([]contract.Object, 0, 20)
		for i := 0; i < 16; i++ {
			srv := "frontend"
			if i == 0 {
				srv = "operator"
			}
			paths = append(paths, contract.Object{
				"client":        contract.Object{"name": "client"},
				"server":        contract.Object{"name": srv},
				"sourcePointer": fmt.Sprintf("/paths/%d/rawFields", i),
				"metric":        contract.Object{"key": primary, "value": 100.0 + float64(i), "unit": "µs"},
			})
		}
		// Row 16 is beyond StageFact's 10-row summary limit and uses nested {name}.
		paths = append(paths, contract.Object{
			"client":        contract.Object{"name": "client"},
			"server":        contract.Object{"name": "kylin-insights-querier"},
			"sourcePointer": "/paths/16/rawFields",
			"metric":        contract.Object{"key": primary, "value": 500.0, "unit": "µs"},
		})
		return contract.JSON(contract.Object{
			"isError": false,
			"structuredContent": contract.Object{
				"data": contract.Object{
					"time":  args["time"],
					"paths": paths,
				},
			},
		})
	}
	return sampleReply(name, args)
}

func (m *listPathsMCP) Close(context.Context) error { return nil }

func TestListPathsDiscoversNestedServerAndScopesThreeTargets(t *testing.T) {
	remote := &listPathsMCP{}
	var sawQuerierInAllowed atomic.Bool
	var thirdBatchTasks atomic.Int32
	model := func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			return textResponse(intent.Card{
				Kind: intent.Open, Client: "client", Dataset: "app-path", Granularity: "minute", WindowAction: "inherit",
			}), nil
		case "planner":
			last := req.Messages[len(req.Messages)-1].Content
			var prog struct {
				KnownServers []string          `json:"known_servers"`
				Facts        []contract.Object `json:"facts"`
			}
			_ = contract.Decode([]byte(last), &prog)
			if len(prog.Facts) == 0 {
				return llm.Response{Calls: []llm.Call{toolCall("p1", "dispatch_business", contract.Object{
					"question": "先查客户端的路径清单",
					"tools":    []string{"insights_list_paths"},
				})}}, nil
			}
			if slices.Contains(prog.KnownServers, "kylin-insights-querier") {
				sawQuerierInAllowed.Store(true)
			}
			if thirdBatchTasks.Add(1) == 1 {
				// Authorize ONLY operator and frontend while declaring 3 targets including querier.
				return llm.Response{Calls: []llm.Call{toolCall("p2", "dispatch_business", contract.Object{
					"question": "取 operator、frontend 和 querier 三条曲线",
					"tools":    []string{"insights_metric_history"},
					"servers":  []string{"operator", "frontend"},
					"targets": []contract.Object{
						{"server": "operator", "metrics": []string{primary}, "granularity": "minute", "required": true},
						{"server": "frontend", "metrics": []string{primary}, "granularity": "minute", "required": true},
						{"server": "kylin-insights-querier", "metrics": []string{primary}, "granularity": "minute", "required": false},
					},
				})}}, nil
			}
			return llm.Response{Calls: []llm.Call{toolCall("close", "close_investigation", contract.Object{"reason": "完成"})}}, nil
		case "worker":
			var payload struct{ Assignment TaskSpec }
			_ = contract.Decode([]byte(req.Messages[1].Content), &payload)
			if slices.Contains(payload.Assignment.Tools, "insights_list_paths") {
				return llm.Response{Calls: []llm.Call{toolCall("lp", "insights_list_paths", contract.Object{
					"filters": []any{contract.Object{"field": "auto_service_0", "op": "eq", "values": []string{"client"}}},
					"time":    testWindow,
				})}}, nil
			}
			// Only operator and frontend are authorized; querier must never go outbound.
			return llm.Response{Calls: []llm.Call{curveCall("operator"), curveCall("frontend")}}, nil
		case "draft":
			return textResponse("已核实 operator 与 frontend，querier 尚未进入本任务授权范围。"), nil
		}
		return llm.Response{}, fmt.Errorf("unexpected %s", req.Purpose)
	}

	s := fixtureService(t, nil, model, 0)
	// Swap transport with listPathsMCP.
	s.transports = func() map[mcp.Family]mcp.Transport { return map[mcp.Family]mcp.Transport{mcp.Business: remote} }
	d := doTurn(t, s, temporal("调查 client 访问各服务时延"))

	if !sawQuerierInAllowed.Load() {
		t.Fatal("nested server.name at row 16 (kylin-insights-querier) was not discovered from full paths list")
	}
	if len(d.Report.TaskResults) != 2 {
		t.Fatalf("tasks = %+v", d.Report.TaskResults)
	}
	tr := d.Report.TaskResults[1]
	if tr.Assessment != "partial" || len(tr.TargetResults) != 3 {
		t.Fatalf("expected partial assessment with 3 targets, got %+v", tr)
	}
	third := tr.TargetResults[2]
	if third.Server != "kylin-insights-querier" || third.Status != "not_authorized" || !strings.Contains(third.Reason, "尚未出站") {
		t.Fatalf("unexpected 3rd target result: %+v", third)
	}
	if !slices.ContainsFunc(d.Report.Limitations, func(l string) bool { return strings.Contains(l, "kylin-insights-querier") }) {
		t.Fatalf("missing querier gap in limitations: %+v", d.Report.Limitations)
	}
}

func TestFailedSeedKeepsSingleTaskGate(t *testing.T) {
	s := fixtureService(t, &fixtureMCP{}, scriptedModel(func(context.Context, llm.Tier, llm.Request) (llm.Response, error) {
		return textResponse("ok"), nil
	}), 0)
	r := &investigation{
		service: s,
		card:    intent.Card{Kind: intent.Open, Client: "client"},
		scope:   memory.Scope{Resource: "client", Window: testWindow},
	}
	a, err := archive.Open(t.TempDir(), archive.Event{}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Journal.Close()
	r.archive = a
	r.counts.TasksExecuted = 1 // First seed task ran...
	_, _ = a.Store(archive.Meta{Status: "error", Family: "business", Tool: "insights_list_paths"}, []byte(`{"isError":true}`))
	if !r.seedPending() {
		t.Fatal("seedPending turned false even though no verified ok data source exists")
	}
	_, _ = a.Store(archive.Meta{Status: "ok", Family: "business", Tool: "insights_list_paths"}, []byte(`{"isError":false}`))
	if r.seedPending() {
		t.Fatal("seedPending stayed true after verified ok data source")
	}
}

func TestAnswerModeScenarios(t *testing.T) {
	type scenario struct {
		name           string
		includeRate    bool
		ratePoints     int
		localOnly      bool
		expectAssess   string
		expectMaxMCP   int64
		expectReuseCnt int
	}
	cases := []scenario{
		{name: "complete_from_shared_zero_mcp", includeRate: true, ratePoints: 7, localOnly: false, expectAssess: "complete", expectMaxMCP: 1, expectReuseCnt: 1},
		{name: "fetch_missing_rate_locally", includeRate: false, ratePoints: 7, localOnly: false, expectAssess: "complete", expectMaxMCP: 2, expectReuseCnt: 0},
		{name: "local_only_missing_rate_escalates", includeRate: false, ratePoints: 7, localOnly: true, expectAssess: "escalate", expectMaxMCP: 1, expectReuseCnt: 0},
		{name: "single_rate_sample_partial", includeRate: true, ratePoints: 1, localOnly: true, expectAssess: "partial", expectMaxMCP: 1, expectReuseCnt: 0},
		{name: "invalid_ref_failed", includeRate: false, ratePoints: 0, localOnly: false, expectAssess: "failed", expectMaxMCP: 1, expectReuseCnt: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mcpCalls atomic.Int64
			var step atomic.Int32
			remote := &fixtureMCP{remote: func(_ context.Context, name string, args contract.Object) (json.RawMessage, error) {
				mcpCalls.Add(1)
				if tc.name == "invalid_ref_failed" && step.Load() > 1 {
					return json.RawMessage(`{"isError":true,"error":"no data"}`), nil
				}
				metrics := contract.Strings(args["metrics"])
				includeRate := tc.includeRate || slices.Contains(metrics, "request_rate")
				return curveWithOptionalRate(args["server"], includeRate, tc.ratePoints)
			}}
			model := func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
				switch req.Purpose {
				case "intent":
					return textResponse(intent.Card{
						Kind: intent.Open, Client: "client", Servers: []string{"frontend"},
						Metrics: []string{primary}, Dataset: "app-path", Granularity: "minute",
						WindowAction: "inherit", RequiredChecks: []string{"peak"},
					}), nil
				case "planner":
					switch step.Add(1) {
					case 1:
						return llm.Response{Calls: []llm.Call{toolCall("d1", "dispatch_business", contract.Object{
							"question": "先获取 frontend 曲线",
							"tools":    []string{"insights_metric_history"},
							"servers":  []string{"frontend"},
						})}}, nil
					case 2:
						var prog struct{ Facts []contract.Object `json:"facts"` }
						_ = contract.Decode([]byte(req.Messages[len(req.Messages)-1].Content), &prog)
						var sids []string
						for _, f := range prog.Facts {
							if id := contract.String(f["source_id"]); id != "" {
								sids = append(sids, id)
							}
						}
						toolsArg := []string{"insights_metric_history"}
						if tc.localOnly {
							toolsArg = []string{}
						}
						return llm.Response{Calls: []llm.Call{toolCall("d2", "dispatch_business", contract.Object{
							"question":    "判断 frontend 峰值时请求速率与前一分钟相比是否上升",
							"return_mode": "answer",
							"tools":       toolsArg,
							"servers":     []string{"frontend"},
							"source_ids":  sids,
							"targets": []contract.Object{{
								"question": "比较峰值分钟和前一分钟请求速率",
								"server":   "frontend", "metrics": []string{"request_rate"}, "granularity": "minute", "required": true,
							}},
						})}}, nil
					default:
						return llm.Response{Calls: []llm.Call{toolCall("close", "close_investigation", contract.Object{"reason": "完成"})}}, nil
					}
				case "worker":
					var payload struct{ Assignment TaskSpec }
					_ = contract.Decode([]byte(req.Messages[1].Content), &payload)
					spec := payload.Assignment
					if spec.Mode == "first_result" {
						metrics := []string{primary}
						if tc.includeRate {
							metrics = append(metrics, "request_rate")
						}
						return llm.Response{Calls: []llm.Call{toolCall("read_frontend", "insights_metric_history", contract.Object{
							"client": "client", "server": "frontend", "datasetId": "app-path",
							"metrics": metrics, "time": testWindow,
						})}}, nil
					}
					if tc.name == "invalid_ref_failed" {
						return llm.Response{Calls: []llm.Call{toolCall("sub", "submit_answer", contract.Object{
							"findings": []string{"未授权编号尝试"},
							"evidence": []contract.Object{{"source_id": "source_00000000000000000000000000000000", "pointer": "/bad"}},
						})}}, nil
					}
					sawIncomplete := false
					fetchedRate := false
					var fetchedSrcID string
					for _, msg := range req.Messages {
						if msg.Role == "tool" {
							if strings.Contains(msg.Content, "missing_target_evidence") {
								sawIncomplete = true
							}
							var obj contract.Object
							if contract.Decode([]byte(msg.Content), &obj) == nil {
								if id := contract.String(obj["source_id"]); id != "" {
									fetchedRate = true
									fetchedSrcID = id
								}
							}
						}
					}
					if sawIncomplete && !fetchedRate && !spec.LocalOnly {
						return llm.Response{Calls: []llm.Call{toolCall("fetch_rate", "insights_metric_history", contract.Object{
							"client": "client", "server": "frontend", "datasetId": "app-path",
							"metrics": []string{"request_rate"}, "time": testWindow,
						})}}, nil
					}
					var srcID string
					if len(spec.SourceIDs) > 0 {
						srcID = spec.SourceIDs[0]
					}
					if fetchedSrcID != "" {
						srcID = fetchedSrcID
					}
					ev := []contract.Object{
						{"source_id": srcID, "pointer": "/structuredContent/data/charts/0/series/0/points/2/1"},
						{"source_id": srcID, "pointer": "/structuredContent/data/charts/0/series/0/points/3/1"},
					}
					if tc.includeRate && tc.ratePoints == 1 {
						ev = []contract.Object{
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/1/series/0/points/0/1"},
						}
					} else if tc.includeRate {
						ev = []contract.Object{
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/1/series/0/points/2/1"},
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/1/series/0/points/3/1"},
						}
					} else if fetchedRate {
						ev = []contract.Object{
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/1/series/0/points/2/1"},
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/1/series/0/points/3/1"},
						}
					} else if tc.localOnly {
						// Even if model tries to submit with latency pointer only, program must escalate (and reject false coverage).
						ev = []contract.Object{
							{"source_id": srcID, "pointer": "/structuredContent/data/charts/0/series/0/points/3/1"},
						}
					}
					return llm.Response{Calls: []llm.Call{toolCall("sub", "submit_answer", contract.Object{
						"findings": []string{"局部研判结论"},
						"evidence": ev,
						"missing":  []string{},
					})}}, nil
				case "draft":
					return textResponse("局部研判交付。"), nil
				}
				return llm.Response{}, fmt.Errorf("unexpected %s", req.Purpose)
			}

			svc := fixtureService(t, remote, model, 0)
			d := doTurn(t, svc, temporal("查 client 到 frontend 的峰值及速率"))
			if mcpCalls.Load() != tc.expectMaxMCP {
				t.Fatalf("mcpCalls=%d, want %d", mcpCalls.Load(), tc.expectMaxMCP)
			}
			if len(d.Report.TaskResults) < 2 {
				t.Fatalf("expected 2 tasks, got %+v", d.Report.TaskResults)
			}
			ansTask := d.Report.TaskResults[1]
			if ansTask.Assessment != tc.expectAssess {
				t.Fatalf("assessment=%q, want %q (task=%+v)", ansTask.Assessment, tc.expectAssess, ansTask)
			}
			if d.Report.Counts.EvidenceReuseTasks != tc.expectReuseCnt {
				t.Fatalf("EvidenceReuseTasks=%d, want %d", d.Report.Counts.EvidenceReuseTasks, tc.expectReuseCnt)
			}
		})
	}
}

func curveWithOptionalRate(server any, includeRate bool, ratePoints int) (json.RawMessage, error) {
	filters := []any{
		contract.Object{"field": "auto_service_0", "op": "eq", "values": []any{"client"}},
		contract.Object{"field": "auto_service_1", "op": "eq", "values": []any{server}},
	}
	meta := contract.Object{
		"requested": contract.Object{"datasetId": "app-path", "filters": filters, "time": testWindow},
		"constructed": contract.Object{"appliedFilters": filters, "requests": []any{
			contract.Object{"source": contract.Object{"database": "metrics", "table": "app"}, "interval": 60, "dataSource": "1m", "groupBy": []string{"toi"}},
		}},
	}
	latPts := []any{}
	for i, n := range []float64{5, 6, 11.5, 100, 4, 4, 6} {
		latPts = append(latPts, []any{(testWindow.Start + int64(i)*60) * 1000, n})
	}
	charts := []any{}
	if ratePoints != -1 {
		charts = append(charts, contract.Object{"metricKey": primary, "unit": "µs", "series": []any{contract.Object{"points": latPts}}})
	}
	if includeRate {
		ratePts := []any{}
		vals := []float64{0.1, 0.1, 6.68333, 0.233333, 0.05, 0.05, 0.05}
		if ratePoints == 1 {
			vals = []float64{0.233333}
		}
		for i, v := range vals {
			ratePts = append(ratePts, []any{(testWindow.Start + int64(i)*60) * 1000, v})
		}
		charts = append(charts, contract.Object{"metricKey": "request_rate", "unit": "/s", "series": []any{contract.Object{"points": ratePts}}})
	}
	return contract.JSON(contract.Object{
		"isError": false,
		"structuredContent": contract.Object{
			"data": contract.Object{"time": testWindow, "queryMeta": meta, "charts": charts},
		},
	})
}
