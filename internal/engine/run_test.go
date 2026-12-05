package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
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
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

const primary = "server_response_time"

var testWindow = contract.Window{Start: 10080, End: 10440}

type scriptedModel func(context.Context, llm.Tier, llm.Request) (llm.Response, error)

func (m scriptedModel) Complete(ctx context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
	return m(ctx, tier, req)
}

type fixtureMCP struct {
	open   atomic.Int64
	calls  atomic.Int64
	remote func(context.Context, string, contract.Object) (json.RawMessage, error)
}

func (m *fixtureMCP) Open(context.Context) ([]mcp.Tool, error) {
	m.open.Add(1)
	return []mcp.Tool{
		{Name: "insights_metric_history", InputSchema: []byte(`{"type":"object","required":["client","server","metrics","datasetId","time"],"properties":{"server":{"type":"string"},"client":{"type":"string"},"metrics":{"type":"array","items":{"type":"string"}},"datasetId":{"type":"string"},"time":{"type":"object","properties":{"start":{"type":"integer"},"end":{"type":"integer"}}}}}`)},
		{Name: "insights_query_metrics", InputSchema: []byte(`{"type":"object","required":["plans","time"]}`)},
	}, nil
}
func (m *fixtureMCP) Call(ctx context.Context, name string, args contract.Object, started func(string)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if started != nil {
		started(contract.ID("qry"))
	}
	m.calls.Add(1)
	if m.remote != nil {
		return m.remote(ctx, name, args)
	}
	return sampleReply(name, args)
}
func (m *fixtureMCP) Close(context.Context) error { return nil }

func sampleReply(name string, args contract.Object) (json.RawMessage, error) {
	t := args["time"]
	meta := func(filters any) contract.Object {
		return contract.Object{"requested": contract.Object{"datasetId": "app-path", "filters": filters, "time": t},
			"constructed": contract.Object{"appliedFilters": filters, "requests": []any{
				contract.Object{"source": contract.Object{"database": "metrics", "table": "app"}, "interval": 60, "dataSource": "1m", "groupBy": []string{"toi"}}}},
			"coverage": contract.Object{"selection": "history_samples", "returnedRows": 7}}
	}
	var data contract.Object
	if name == "insights_metric_history" {
		filters := []any{
			contract.Object{"field": "auto_service_0", "op": "eq", "values": []any{args["client"]}},
			contract.Object{"field": "auto_service_1", "op": "eq", "values": []any{args["server"]}},
		}
		points := []any{}
		for i, n := range []float64{5, 6, 11.5, 100, 4, 4, 6} {
			if args["server"] == "operator" {
				n = []float64{150, 156, 153, 151, 144, 142, 149}[i]
			}
			points = append(points, []any{(testWindow.Start + int64(i)*60) * 1000, n})
		}
		data = contract.Object{"time": t, "queryMeta": meta(filters), "metrics": []any{
			contract.Object{"key": primary, "unit": "µs", "stats": contract.Object{"max": 100}}},
			"charts": []any{contract.Object{"metricKey": primary, "unit": "µs", "series": []any{contract.Object{"points": points}}}}}
	} else {
		plan := contract.Map(contract.List(args["plans"])[0])
		data = contract.Object{"results": []any{contract.Object{"datasetId": "app-path", "window": t, "queryMeta": meta(plan["filters"]),
			"metrics": []any{contract.Object{"key": primary, "unit": "µs"}},
			"rows":    []any{contract.Object{"label": "client → frontend @s", "values": contract.Object{primary: contract.Object{"last": 11.5}}}},
		}}}
	}
	return contract.JSON(contract.Object{"isError": false, "structuredContent": contract.Object{"data": data}})
}
func fixtureService(t *testing.T, remote *fixtureMCP, model scriptedModel, total time.Duration) *Service {
	t.Helper()
	conf, err := config.From(func(key string) string {
		switch key {
		case "RCAGENT_MCP_PROFILE":
			return "business"
		case "RCAGENT_BUSINESS_MCP_URL":
			return "http://fixture.invalid"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	conf.Workspace = t.TempDir()
	service, err := New(context.Background(), conf, Options{Model: model, Total: total, Transports: func() map[mcp.Family]mcp.Transport { return map[mcp.Family]mcp.Transport{mcp.Business: remote} }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return service
}
func doTurn(t *testing.T, s *Service, input contract.Input) Delivery {
	t.Helper()
	ad, err := s.Admit(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Execute(context.Background(), ad, input, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func textResponse(value any) llm.Response {
	text, ok := value.(string)
	if !ok {
		raw, _ := contract.JSON(value)
		text = string(raw)
	}
	return llm.Response{Text: text, Usage: llm.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 80, Reported: true, CacheReported: true}}
}
func toolCall(id, name string, args contract.Object) llm.Call {
	raw, _ := contract.JSON(args)
	return llm.Call{ID: id, Type: "function", Function: llm.Function{Name: name, Arguments: string(raw)}}
}
func curveCall(server string) llm.Call {
	return toolCall("read_"+server, "insights_metric_history", contract.Object{"client": "client", "server": server,
		"datasetId": "app-path", "metrics": []string{primary}, "time": testWindow})
}
func temporal(question string) contract.Input {
	return contract.Input{"incident_text": question, "target_resource": "client", "query_window": contract.Object{"start": testWindow.Start, "end": testWindow.End}}
}
func TestDirectMetricsHasNoWorker(t *testing.T) {
	remote := &fixtureMCP{}
	model := func(_ context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
		if tier != llm.Fast || req.Purpose != "draft" || req.ToolChoice != "none" {
			t.Errorf("unexpected model request %s %s %s", tier, req.Purpose, req.ToolChoice)
		}
		return textResponse("窗口统计已核实。"), nil
	}
	s := fixtureService(t, remote, model, 0)
	in := contract.Input{"query_window": contract.Object{"start": testWindow.Start, "end": testWindow.End}, "metric_query": contract.Object{
		"dataset": "app-path", "client": "client", "servers": []string{"frontend"}, "metrics": []string{primary}}}
	d := doTurn(t, s, in)
	r := d.Report
	if !r.Counts.ZeroWorker || r.Counts.WorkerRounds != 0 || r.Counts.BusinessCalls != 1 || r.Counts.ModelRounds != 1 {
		t.Fatalf("counts %+v", r.Counts)
	}
	if len(r.VerifiedEvidenceCards) != 1 || fmt.Sprint(r.VerifiedEvidenceCards[0].Value) != "11.5" || r.NarrativeBody != "窗口统计已核实。" {
		t.Fatalf("report %+v", r)
	}
}

func TestTemporalFirstResultAndHistoricalFollowup(t *testing.T) {
	var remote fixtureMCP
	var mu sync.Mutex
	var tiers []llm.Tier
	model := func(_ context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			if strings.Contains(req.Messages[1].Content, "峰前呢") {
				return textResponse(intent.Card{Kind: intent.Local, Client: "client", Servers: []string{"frontend"}, Metrics: []string{primary},
					Granularity: "minute", WindowAction: "inherit", RequiredChecks: []string{"minute"}, Anchor: "peak", AnchorServer: "frontend", MinuteOffset: -1}), nil
			}
			return textResponse(intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend", "operator"}, Metrics: []string{primary},
				Granularity: "minute", WindowAction: "inherit", RequiredChecks: []string{"peak_and_adjacent", "shape", "same_minute_direction"},
				Anchor: "peak", AnchorServer: "frontend", FocusServer: "operator"}), nil
		case "planner":
			return llm.Response{Calls: []llm.Call{toolCall("dispatch", "dispatch_business", contract.Object{
				"question": "读两条已确认的曲线", "tools": []string{"insights_metric_history"}})}}, nil
		case "worker":
			return llm.Response{Calls: []llm.Call{curveCall("frontend"), curveCall("operator")}}, nil
		case "draft":
			mu.Lock()
			tiers = append(tiers, tier)
			mu.Unlock()
			return textResponse("两条已确认路径各有可核查的分钟样本。"), nil
		}
		return llm.Response{}, fmt.Errorf("unexpected: %s", req.Purpose)
	}
	s := fixtureService(t, &remote, model, 0)
	d := doTurn(t, s, temporal("查 client 到 frontend 与 operator 的峰值和形态"))
	r := d.Report
	if r.Counts.TasksExecuted != 1 || r.Counts.BusinessCalls != 2 || r.Counts.WorkerRounds != 1 || r.Counts.WorkerSummaries != 0 || r.Counts.FactHandoffs != 1 {
		t.Fatalf("counts %+v", r.Counts)
	}
	if len(r.Limitations) != 0 || !strings.Contains(r.Body, "核实数据卡片") || strings.Count(r.Body, r.NarrativeBody) != 1 {
		t.Fatalf("report %s %+v", r.Body, r.Limitations)
	}
	for _, card := range r.VerifiedEvidenceCards {
		if card.Kind == "shape" || card.Kind == "direction" {
			continue
		}
		var meta archive.Meta
		for _, s := range r.Sources {
			if s.ID == card.SourceID {
				meta = s
				break
			}
		}
		raw, err := os.ReadFile(meta.RawPath)
		if err != nil {
			t.Fatal(err)
		}
		value, err := archive.Pointer(raw, card.Pointer)
		if err != nil || string(value) != fmt.Sprint(card.Value) {
			t.Fatalf("card %v value %s: %v", card, value, err)
		}
	}
	d = doTurn(t, s, contract.Input{"incident_text": "frontend 峰前呢？", "incident_id": d.IncidentID})
	if len(d.Report.VerifiedEvidenceCards) != 1 || d.Report.Counts.MCPCalls != 0 || remote.open.Load() != 1 ||
		fmt.Sprint(d.Report.VerifiedEvidenceCards[0].Value) != "11.5" || !slices.Equal(tiers, []llm.Tier{llm.Strong, llm.Fast}) {
		t.Fatalf("followup %+v model tiers %v MCP opens %d", d.Report, tiers, remote.open.Load())
	}
}

func TestClarificationRefusesInventedObject(t *testing.T) {
	var remote fixtureMCP
	s := fixtureService(t, &remote, func(_ context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
		if tier != llm.Fast || req.Purpose != "intent" {
			t.Errorf("unexpected %s %s", tier, req.Purpose)
		}
		return textResponse(intent.Card{Kind: intent.Direct, Client: "client", Servers: []string{"made-up"}, Metrics: []string{primary}, WindowAction: "inherit"}), nil
	}, 0)
	d := doTurn(t, s, temporal("查 client 请求的时延"))
	if d.Report.AnswerSource != "program_clarification" || len(d.Report.Intent.Servers) > 0 || remote.open.Load() != 0 {
		t.Fatalf("clarification %+v", d.Report)
	}
}
