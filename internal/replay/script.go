package replay

import (
	"context"
	"fmt"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

const latency = "server_response_time"
const frontend = "frontend"
const operator = "clickhouse-operator-altinity-clickhouse-operator-metrics"

type scripted struct {
	id     string
	turn   turnFixture
	client string
}

func (m *scripted) Complete(ctx context.Context, _ llm.Tier, request llm.Request) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	switch request.Purpose {
	case "intent":
		return text(m.card()), nil
	case "planner":
		return m.plan(request), nil
	case "worker":
		return m.worker(request)
	case "draft", "focused_review":
		return text(m.narrative(request)), nil
	case "compaction", "incident_compaction":
		return text("早期监控原文仍可以按来源回读。"), nil
	}
	return llm.Response{}, fmt.Errorf("unexpected scripted role %q", request.Purpose)
}
func (m *scripted) open() bool { return m.id == "prd50-open" || m.id == "prd56-open" }
func (m *scripted) card() intent.Card {
	c := intent.Card{Kind: intent.Temporal, Client: m.client, Servers: []string{frontend}, Metrics: []string{latency}, Dataset: "app-path",
		Granularity: "minute", WindowAction: "inherit", RequiredChecks: []string{"peak", "curve"}}
	if m.open() {
		c.Kind, c.Servers, c.RequiredChecks = intent.Open, nil, nil
		return c
	}
	if m.id == "prd50-dual-path" {
		c.Servers = []string{frontend, operator}
		c.RequiredChecks = []string{"peak_and_adjacent", "same_minute_direction", "shape"}
		c.Anchor, c.AnchorServer, c.FocusServer = "peak", frontend, operator
		return c
	}
	switch m.turn.Turn {
	case 2:
		c.Kind = intent.Local
		c.RequiredChecks = []string{"minute"}
		c.Anchor, c.AnchorServer, c.MinuteOffset = "peak", frontend, -1
	case 3:
		c.Servers, c.RequiredChecks = []string{operator}, []string{"curve", "minute"}
		c.Anchor = "previous"
	case 4:
		c.Kind = intent.Local
		c.Servers, c.RequiredChecks = []string{frontend, operator}, []string{"minute", "same_minute_direction"}
		c.Anchor, c.AnchorServer, c.FocusServer = "peak", frontend, operator
	}
	return c
}
func (m *scripted) plan(req llm.Request) llm.Response {
	c := m.card()
	if m.open() {
		var progress struct {
			KnownServers []string `json:"known_servers"`
			Facts        []contract.Object
		}
		_ = contract.Decode([]byte(req.Messages[len(req.Messages)-1].Content), &progress)
		if len(progress.Facts) == 0 {
			return calls(call("seed", "dispatch_business", contract.Object{"question": "查已知客户端的窗口排名以发现路径",
				"tools": []string{"insights_query_metrics"}}))
		}
		for _, fact := range progress.Facts {
			if fact["tool"] == "insights_metric_history" {
				return calls(call("close", "close_investigation", contract.Object{"reason": "已获得可比较路径的分钟原文，保留覆盖和根因缺口。"}))
			}
		}
		var targets []string
		for _, entry := range m.turn.Receipts {
			server := contract.String(entry.Arguments["server"])
			if entry.Tool == "insights_metric_history" && slices.Contains(progress.KnownServers, server) {
				targets = append(targets, server)
			}
		}
		if len(targets) == 0 {
			return calls(call("close", "close_investigation", contract.Object{"reason": "排名已归档，没有可对照的已录制曲线。"}))
		}
		return calls(call("curves", "dispatch_business", contract.Object{"question": "对照排名已确认路径的分钟曲线",
			"tools": []string{"insights_metric_history"}, "servers": targets}))
	}
	return calls(call("curves", "dispatch_business", contract.Object{"question": "读取任务卡要求的有向路径分钟曲线",
		"tools": []string{"insights_metric_history"}, "servers": c.Servers}))
}
func (m *scripted) worker(req llm.Request) (llm.Response, error) {
	var payload struct{ Assignment engine.TaskSpec }
	if err := contract.Decode([]byte(req.Messages[1].Content), &payload); err != nil {
		return llm.Response{}, err
	}
	spec := payload.Assignment
	reply := []llm.Call{}
	for _, entry := range m.turn.Receipts {
		if !slices.Contains(spec.Tools, entry.Tool) && !(entry.Tool == "insights_catalog" && m.id == "prd53-multiturn") {
			continue
		}
		if service := contract.String(entry.Arguments["server"]); service != "" && !slices.Contains(spec.Servers, service) {
			continue
		}
		reply = append(reply, call(fmt.Sprintf("fixture_%d", len(reply)+1), entry.Tool, entry.Arguments))
	}
	if len(reply) == 0 {
		return llm.Response{}, fmt.Errorf("no fixture for the approved tools %v", spec.Tools)
	}
	return calls(reply...), nil
}

// Numeric facts come from the engine's evidence projection. The fixture model
// has no access to response bodies or independent scoring files.
func (m *scripted) narrative(req llm.Request) string {
	if m.open() {
		return "已核对该客户端部分出站路径的响应时延和分钟请求率。诊断归因仍缺少同窗日志、链路和资源证据，根因未确认。"
	}
	progress := req.Messages[len(req.Messages)-1].Content
	for index := 0; index < len(progress); index++ {
		if progress[index] != '\n' {
			continue
		}
		var data struct{ Evidence engine.Assessment }
		if contract.Decode([]byte(progress[index+1:]), &data) != nil {
			continue
		}
		for _, c := range data.Evidence.Cards {
			if c.Kind == "minute" && len(m.card().Servers) == 1 {
				return fmt.Sprintf("%s 在 %s 的%s为 %v %s，原值来自同一路径的分钟样本。", c.Server, c.TimeLabel, c.Metric, c.Value, c.Unit)
			}
		}
	}
	return "本轮按请求的查询窗核对了已有的有向路径分钟样本，时间、原值与查询覆盖见核实卡片。"
}
func call(id, name string, args contract.Object) llm.Call {
	raw, _ := contract.JSON(args)
	return llm.Call{ID: id, Type: "function", Function: llm.Function{Name: name, Arguments: string(raw)}}
}
func calls(items ...llm.Call) llm.Response { return llm.Response{Calls: items} }
func text(value any) llm.Response {
	if s, ok := value.(string); ok {
		return llm.Response{Text: s}
	}
	raw, _ := contract.JSON(value)
	return llm.Response{Text: string(raw)}
}
