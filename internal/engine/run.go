package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func (r *investigation) run() (Delivery, memory.Saved) {
	r.emit("run_started", "system", contract.Object{"turn_seq": r.admission.Seq})
	r.prior = r.history()
	interrupted := r.interruptedReceipts()
	r.resolveContinuation(interrupted)
	var err error
	r.card, r.scope, err = intent.Resolve(r.evidence, r, r.input, r.prior, r.service.dict)
	if err != nil {
		r.emit("intent_resolution_error", "intent", contract.Object{"error": err.Error()})
		r.limits = append(r.limits, "意图模型未返回有效任务卡，按可确认范围继续。")
	}
	if r.scope.Resource == "" && r.card.Client != "" {
		r.scope.Resource = r.card.Client
	}
	r.emit("intent_resolved", "system", contract.Object{"intent_card": r.card})
	if r.card.MissingClarification != "" {
		return r.completeReport(r.card.MissingClarification, "completed", "", "program_clarification")
	}
	if r.scope.Namespace != "" && !slices.Contains(r.service.Config.Namespaces, "*") && !slices.Contains(r.service.Config.Namespaces, r.scope.Namespace) {
		return r.completeReport("请确认在当前访问范围内的命名空间。", "completed", "", "program_clarification")
	}
	if r.card.WindowAction != "refresh" {
		r.service.Memory.MountHistory(r.evidence, r.archive, r.admission.History, r.scope, r.service.Config, r.service.PythonReference)
		r.mountInterrupted(interrupted)
	}
	r.tier = llm.Fast
	r.updateEvidence()
	r.emit("incident_restored", "system", contract.Object{"loaded_turns": len(r.admission.History), "historical_sources": len(r.archive.Index())})
	if r.localReady() {
		r.count(func(c *Counts) { c.HistoryHits = len(r.result.Cards) })
		r.emit("historical_query_hit", "system", contract.Object{"mcp_call_started": false, "cards": len(r.result.Cards)})
		r.stack = llm.NewStack(plannerRules, r.taskContext(), plannerTools())
		r.stack.SetReconciler(r.newRoleReconciler("planner", TaskSpec{}))
		return r.finish()
	}
	if r.card.Kind == intent.Open || r.card.Kind == intent.Temporal {
		r.tier = llm.Strong
	}
	if r.card.JoinFamilies || len(r.result.Conflicts) > 0 {
		r.escalate("planner", "cross_source_or_conflicting_evidence")
	}
	r.mcp = mcp.NewRun(r.service.Config.Profile, r.scope.Window, r.service.Config.Namespaces, r.service.transports(), r.service.tools)
	r.stack = llm.NewStack(plannerRules, r.taskContext(), plannerTools())
	r.stack.SetReconciler(r.newRoleReconciler("planner", TaskSpec{}))
	if r.card.CalculationRequired && r.localDataReady() {
		r.plan()
		return r.finish()
	}
	if err = r.ensureMCPOpen(); err != nil {
		r.limits = append(r.limits, "当前运行没有可用的监控工具。")
		r.emit("mcp_discovery_failed", "system", contract.Object{"error": err.Error()})
		return r.finish()
	}
	if r.card.Kind == intent.Direct && r.card.Granularity == "window" && (r.service.Config.Profile == "business" || r.service.Config.Profile == "integrated") {
		r.tryDirect()
		r.updateEvidence()
		if r.ready() && !r.needsCalculation() {
			return r.finish()
		}
	}
	r.plan()
	return r.finish()
}

func (r *investigation) ensureMCPOpen() error {
	if r == nil || r.mcp == nil {
		return errors.New("当前运行没有可用的监控工具。")
	}
	r.mcpMu.Lock()
	defer r.mcpMu.Unlock()
	if r.mcpOpened {
		return r.mcpOpenErr
	}
	r.mcpOpenErr = r.mcp.Open(r.evidence)
	r.mcpOpened = true
	return r.mcpOpenErr
}

func (r *investigation) needsCalculation() bool {
	if !r.card.CalculationRequired {
		return false
	}
	r.mu.Lock()
	done := r.calcBlockReason != "" || r.calculationComplete()
	r.mu.Unlock()
	return !done
}

func (r *investigation) localDataReady() bool {
	if r.card.Kind == intent.Local && r.card.Granularity == "window" && r.card.WindowAction == "inherit" &&
		len(r.card.RequiredChecks) == 0 && len(r.archive.Index()) > 0 {
		return true
	}
	return r.card.Kind != intent.Open && r.ready()
}

func (r *investigation) localReady() bool {
	return r.localDataReady() && !r.needsCalculation()
}
func (r *investigation) ready() bool {
	return len(r.result.Cards) > 0 && len(r.result.Missing) == 0 && len(r.result.Conflicts) == 0
}
func (r *investigation) updateEvidence() {
	previous := len(r.result.Cards)
	r.result = assess(r.card, r.archive.All(), r.prior.Minute)
	if n := len(r.result.Cards); n > previous {
		sources := []string{}
		for _, card := range r.result.Cards {
			if !slices.Contains(sources, card.SourceID) {
				sources = append(sources, card.SourceID)
			}
		}
		r.emit("verified_finding", "system", contract.Object{"text": fmt.Sprintf("已从原始回执核实 %d 项数据。", n), "card_count": n,
			"source_ids": sources, "next_checks": r.result.Missing})
	}
}
func (r *investigation) finish() (Delivery, memory.Saved) {
	status, reason, source := "completed", "", "model"
	if errors.Is(r.evidence.Err(), context.DeadlineExceeded) {
		r.emit("evidence_phase_expired", "system", contract.Object{"verified_cards": len(r.result.Cards)})
	}
	var draft string
	var err error
	contextLimited := r.plannerContextStopped || (r.contextExhausted.Load() && !r.ready())
	if contextLimited && r.evidence.Err() == nil {
		r.limits = append(r.limits, "模型输入超过上下文上限，已用程序整理核实结果，尚未完成的检查见证据缺口。")
	}
	if r.write.Err() == nil && !contextLimited {
		progress := r.closeoutContext()
		purpose := "draft"
		if r.input["review_mode"] == "focused" {
			purpose = "focused_review"
			progress = "逐项核对数字、单位、时间窗与来源，再交付复核后的正文。\n" + progress
		}
		response, modelErr := r.Complete(r.write, r.tier, r.stack.Request(purpose, progress, false))
		draft, err = strings.TrimSpace(response.Text), modelErr
		if llm.IsInputOverflow(err) && r.write.Err() == nil {
			r.contextExhausted.Store(true)
			r.limits = append(r.limits, "成稿输入超过上下文上限，已核实数据和待查项见下方。")
		}
		if len(response.Calls) > 0 && err == nil {
			err = errors.New("closeout returned tool calls")
		}
	} else {
		err = r.write.Err()
	}
	switch {
	case errors.Is(r.export.Err(), context.Canceled):
		status, reason = "cancelled", "user_cancel"
		r.limits = append(r.limits, "调查已取消，保留已核验的取证结果。")
	case r.write.Err() != nil:
		status, reason = "timeout", "budget_generation"
		r.limits = append(r.limits, "成稿达到时间上限，保留已收到的草稿和核实数据。")
	case errors.Is(r.evidence.Err(), context.DeadlineExceeded):
		status, reason = "timeout", "budget_evidence"
		r.limits = append(r.limits, "远程取证达到时间上限，结论仅覆盖已经核实的样本。")
	}
	if err != nil && draft != "" {
		_ = r.archive.SaveText("draft.md", draft+"\n")
		r.emit("partial_draft_saved", "planner", contract.Object{"chars": len([]rune(draft))})
		draft = "以下为中断前收到的模型草稿，已核实数据见下方卡片。\n\n" + draft
		source = "program_partial"
	}
	if draft == "" {
		source = "program_partial"
		draft = "调查已结束。"
		if len(r.result.Cards) > 0 || len(r.calcCards()) > 0 {
			source = "program_verified"
			draft = "已从归档监控原文核实下列样本与计算结果。"
		} else if len(r.archive.Index()) > 0 {
			draft = "本轮已保存工具原文，可按来源回读。当前证据不足以确认请求的监控数值。"
		} else {
			draft = "当前没有可核实的监控数据。"
		}
	}
	return r.completeReport(draft, status, reason, source)
}

func (r *investigation) Complete(ctx context.Context, tier llm.Tier, req llm.Request) (llm.Response, error) {
	role := req.Purpose
	req.Event = func(kind string, data map[string]any) { r.emit(kind, role, data) }
	started := time.Now()
	result, err := r.service.model.Complete(ctx, tier, req)
	elapsed := time.Since(started).Seconds()
	status := "ok"
	if err != nil {
		status = "interrupted"
	}
	r.mu.Lock()
	r.usage = append(r.usage, ModelUsage{Role: role, Tier: tier, Thinking: result.Thinking, Usage: result.Usage, Status: status, ElapsedSeconds: elapsed})
	r.counts.ModelRounds++
	switch role {
	case "worker", "worker_draft":
		r.counts.WorkerRounds++
	case "planner", "draft", "focused_review":
		r.counts.PlannerRounds++
	}
	if role == "worker_draft" {
		r.counts.WorkerSummaries++
	}
	r.mu.Unlock()
	r.emit("model_round_finished", role, contract.Object{"tier": tier, "thinking": result.Thinking, "usage": result.Usage, "status": status, "duration_seconds": elapsed})
	return result, err
}

func (r *investigation) escalate(role, why string) {
	if role == "planner" {
		r.tier = llm.Strong
	}
	r.emit("model_escalated", role, contract.Object{"reason": why, "tier": llm.Strong})
}
func (r *investigation) taskContext() string {
	payload, _ := contract.JSON(contract.Object{"question": r.input.Question(), "scope": r.scope, "intent": r.card, "history": r.prior.Tail,
		"available_roles": r.service.Config.Profile, "concepts": r.service.dict.Matches(r.input.Question())})
	return string(payload)
}
func (r *investigation) closeoutContext() string {
	payload := contract.Object{"evidence": r.result, "archived_facts": r.facts(), "limitations": r.limits,
		"stage": "final", "root_cause_status": "unresolved"}
	if cards := r.calcCards(); len(cards) > 0 {
		payload["calculation_cards"] = cards
	}
	data, _ := contract.JSON(payload)
	return "按用户语言直接交付正文。程序会独立展示核实卡片与计算结果卡片。只能引用提供的原文时间、单位、范围与数据，说明可确认的观察和待补证的问题。没有足够证据时明确根因未确认。避免重复列出卡片和自报执行过程。\n" + string(data)
}
func (r *investigation) facts() []contract.Object {
	all := r.archive.All()
	items := []contract.Object{}
	for _, raw := range all[max(0, len(all)-14):] {
		if fact := archive.StageFact(raw); fact != nil {
			items = append(items, fact)
		} else {
			items = append(items, contract.Object{"source_id": raw.ID, "tool": raw.Tool, "status": raw.Status,
				"read_entry": contract.Object{"source_id": raw.ID, "pointer": ""}})
		}
	}
	return items
}
func (r *investigation) history() intent.Prior {
	prior := intent.Prior{}
	rows := r.admission.History
	if len(rows) == 0 {
		return prior
	}
	saved := rows[len(rows)-1].Saved()
	prior.Scope = saved.Scope()
	minute, _ := contract.Int(saved.Frame["minute"])
	prior.Minute = minute
	raw, _ := contract.JSON(saved.Frame["intent_card"])
	_ = contract.Decode(raw, &prior.Card)
	for _, row := range rows {
		saved := row.Saved()
		scope := saved.Scope()
		if scope.Cluster != prior.Scope.Cluster || scope.Namespace != prior.Scope.Namespace || scope.Resource != prior.Scope.Resource {
			continue
		}
		for _, ref := range saved.Refs {
			if ref.Meta.Status != "ok" || !memory.RouteMatches(ref.Meta, r.service.Config) {
				continue
			}
			source, err := r.service.Memory.ReadOriginal(r.evidence, row, ref.Meta, r.service.PythonReference)
			if err != nil {
				continue
			}
			for _, v := range []string{contract.String(ref.Meta.Arguments["server"]), contract.String(ref.Meta.Arguments["client"])} {
				if v != "" && !slices.Contains(prior.Paths, v) {
					prior.Paths = append(prior.Paths, v)
				}
			}
			_ = source
		}
	}
	for _, row := range rows[max(0, len(rows)-4):] {
		prior.Tail = append(prior.Tail, projectTurn(row, 3200))
	}
	if len(rows) > 4 {
		old := rows[:len(rows)-4]
		if len(old[len(old)-1].Summary) > 0 {
			r.memorySummary = old[len(old)-1].Summary
		}
		var summaries []contract.Object
		for _, row := range old[max(0, len(old)-8):] {
			summaries = append(summaries, projectTurn(row, 900))
		}
		if payload, _ := contract.JSON(summaries); r.service.Config.ContextTokens > 0 && len(payload)/3 > r.service.Config.ContextTokens/3 {
			res, err := r.Complete(r.evidence, llm.Strong, llm.Request{Purpose: "incident_compaction", Messages: []llm.Message{
				{Role: "system", Content: "压缩已交付轮次。提取任务范围、更正、缺口及原文来源，摘要供导航。"},
				{Role: "user", Content: string(payload)}}})
			if err == nil && len(res.Calls) == 0 && res.Text != "" {
				r.memorySummary, _ = contract.JSON(contract.Object{"text": res.Text, "covered_through": old[len(old)-1].Seq,
					"tail_start": rows[len(rows)-4].Seq, "sources": prior.Paths})
			}
		}
		if len(r.memorySummary) > 0 {
			var summary contract.Object
			_ = contract.Decode(r.memorySummary, &summary)
			prior.Tail = append([]contract.Object{{"unverified_summary": summary}}, prior.Tail...)
		}
	}
	return prior
}
func projectTurn(row memory.Turn, limit int) contract.Object {
	var input contract.Input
	_ = contract.Decode(row.Input, &input)
	saved := row.Saved()
	crop := func(text string) string { runes := []rune(text); return string(runes[:min(limit, len(runes))]) }
	return contract.Object{"seq": row.Seq, "user": crop(input.Question()), "delivered": crop(saved.Body), "pending": saved.Pending,
		"frame": saved.Frame, "read_entry": contract.Object{"seq": row.Seq}}
}
func (r *investigation) applyFailure(reason error) {
	r.emit("planner_interrupted", "planner", contract.Object{"error": reason.Error()})
	if llm.IsInputOverflow(reason) {
		r.plannerContextStopped = true
		return
	}
	if r.evidence.Err() == nil {
		r.limits = append(r.limits, "调查主控中断，保留已收到的监控资料。")
	}
}
