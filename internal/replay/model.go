package replay

import (
	"context"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

type recordedModel struct {
	backend         llm.Model
	fixtures        *fixtureServer
	plannerTurn     *turnFixture
	remaining       int
	unchangedRounds int
}

func (m *recordedModel) Complete(ctx context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
	details, closeReady := m.queryContext(req)
	if details != "" {
		req.Messages = append(req.Messages, llm.Message{Role: "user", Content: details})
	}
	if closeReady {
		// Keep the role's frozen definitions. Finishing this planner round
		// without calls lets the engine apply its existing close checks.
		req.ToolChoice = "none"
	}
	return m.backend.Complete(ctx, tier, req)
}

func (m *recordedModel) queryContext(req llm.Request) (string, bool) {
	if req.Purpose != "planner" && req.Purpose != "worker" {
		return "", false
	}
	turn := m.fixtures.active.Load()
	if turn == nil {
		return "", false
	}
	available := map[string]bool{}
	var task struct{ Assignment engine.TaskSpec }
	if req.Purpose == "worker" {
		for _, tool := range req.Tools {
			available[tool.Function.Name] = true
		}
		if len(req.Messages) > 1 {
			_ = contract.Decode([]byte(req.Messages[1].Content), &task)
		}
	}
	choices := []contract.Object{}
	curves := map[string]bool{}
	for _, record := range turn.Receipts {
		if record.Family != "business" || (req.Purpose == "worker" && !available[record.Tool]) {
			continue
		}
		server := contract.String(record.Arguments["server"])
		key := recordedQuery{turn, record.Tool, replayQueryKey(record.Tool, record.Arguments)}
		if _, alreadyReceived := m.fixtures.served.Load(key); alreadyReceived {
			if record.Tool == "insights_metric_history" && server != "" {
				curves[server] = true
			}
			continue
		}
		if server != "" && len(task.Assignment.Servers) > 0 && !slices.Contains(task.Assignment.Servers, server) {
			continue
		}
		choices = append(choices, contract.Object{"tool": record.Tool, "arguments": record.Arguments})
	}
	var instruction string
	if req.Purpose == "planner" {
		instruction = "这是离线回放。取数必须从下面尚未取得的录制查询选择，用 dispatch_business 和 first_result。先确认候选路径，然后把多条已经确认且有录制回执的独立分钟查询放在同一个任务里。到手后的证据可在本地回读。清单未列的参数没有录制覆盖，留作缺口。"
		if len(req.Messages) > 0 {
			var progress struct {
				CanClose     bool     `json:"can_close"`
				KnownServers []string `json:"known_servers"`
			}
			_ = contract.Decode([]byte(req.Messages[len(req.Messages)-1].Content), &progress)
			remainingCurves := slices.ContainsFunc(choices, func(record contract.Object) bool {
				return record["tool"] == "insights_metric_history" && slices.Contains(progress.KnownServers, contract.String(contract.Map(record["arguments"])["server"]))
			})
			m.trackProgress(turn, len(choices))
			if progress.CanClose && (len(choices) == 0 || (len(curves) >= 2 && (!remainingCurves || m.unchangedRounds >= 2))) {
				return "本轮已有可收尾的原文证据。请用一句话确认进入成稿阶段，后续成稿会按核实样本、覆盖和待查项交付。", true
			}
		}
	} else {
		instruction = "这是离线回放。仅使用下面尚未取得且符合任务的录制参数。把对应 arguments 对象原样作为工具参数，保留窗口、过滤器和指标列表。若无剩余匹配条目，说明录制覆盖已用尽。"
		if task.Assignment.Mode == "first_result" {
			instruction += " 同批提交任务范围内的独立目标取数，结算直接交回。"
		}
	}
	raw, _ := contract.JSON(choices)
	return instruction + "\n" + string(raw), false
}

func (m *recordedModel) trackProgress(turn *turnFixture, remaining int) {
	if m.plannerTurn == turn && m.remaining == remaining {
		m.unchangedRounds++
	} else {
		m.unchangedRounds = 0
	}
	m.plannerTurn, m.remaining = turn, remaining
}
