package engine

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type Delivery struct {
	Report          Report `json:"final_report"`
	Root            string `json:"workspace_root"`
	RunID           string `json:"run_id"`
	IncidentID      string `json:"incident_id"`
	MessageID       string `json:"message_id"`
	ExecutionStatus string `json:"execution_status"`
}

type Report struct {
	Runtime               string                 `json:"runtime"`
	RunID                 string                 `json:"run_id"`
	IncidentID            string                 `json:"incident_id"`
	ConversationID        string                 `json:"conversation_id"`
	MessageID             string                 `json:"message_id"`
	TurnSeq               int                    `json:"turn_seq"`
	ExecutionStatus       string                 `json:"execution_status"`
	AnswerStatus          string                 `json:"answer_status"`
	AnswerSource          string                 `json:"answer_source"`
	EvidenceStatus        string                 `json:"evidence_status"`
	DeliveryStatus        string                 `json:"delivery_status"`
	RootCauseStatus       string                 `json:"root_cause_status"`
	ReviewStatus          string                 `json:"review_status"`
	ReviewMode            string                 `json:"review_mode"`
	DispatchStatus        string                 `json:"dispatch_status"`
	BudgetLimited         bool                   `json:"budget_limited"`
	StopReason            string                 `json:"stop_reason,omitempty"`
	Elapsed               float64                `json:"elapsed_seconds"`
	Body                  string                 `json:"body"`
	NarrativeBody         string                 `json:"narrative_body"`
	VerifiedEvidenceCards []archive.EvidenceCard `json:"evidence_cards"`
	CalculationCards      []archive.CalcCard     `json:"calculation_cards,omitempty"`
	Limitations           []string               `json:"limitations"`
	Sources               []archive.Meta         `json:"sources"`
	Historical            []archive.Meta         `json:"historical_sources"`
	TaskResults           []TaskResult           `json:"task_results"`
	Counts                Counts                 `json:"execution_counts"`
	ModelRounds           []ModelUsage           `json:"model_usage"`
	TokenUsage            TokenStats             `json:"token_usage"`
	DraftTokenUsage       TokenStats             `json:"draft_token_usage"`
	Intent                intent.Card            `json:"intent_card"`
}
type Counts struct {
	MCPCalls           int  `json:"all_mcp_calls"`
	BusinessCalls      int  `json:"remote_business_calls"`
	NativeCalls        int  `json:"remote_native_calls"`
	HistoryHits        int  `json:"historical_query_hits"`
	DirectQueries      int  `json:"direct_queries"`
	TasksAccepted      int  `json:"tasks_accepted"`
	TasksExecuted      int  `json:"tasks_executed"`
	SourcesReceived    int  `json:"sources_received"`
	Rejections         int  `json:"rejected_items"`
	DispatchCalls      int  `json:"dispatch_calls"`
	PlannerRounds      int  `json:"planner_model_rounds"`
	WorkerRounds       int  `json:"worker_model_rounds"`
	WorkerSummaries    int  `json:"worker_summary_rounds"`
	ModelRounds        int  `json:"model_rounds"`
	FactHandoffs       int  `json:"fact_handoffs"`
	ZeroWorker         bool `json:"zero_worker"`
	EvidenceReuseTasks int  `json:"evidence_reuse_tasks,omitempty"`
	LogicalQueries     int  `json:"logical_queries,omitempty"`
	RunCacheHits       int  `json:"run_cache_hits,omitempty"`
	SingleflightWaits  int  `json:"singleflight_waits,omitempty"`
	OutboundQueries    int  `json:"outbound_queries,omitempty"`
	PeakToolSlots      int  `json:"peak_tool_slots,omitempty"`
}
type ModelUsage struct {
	Role           string    `json:"role"`
	Tier           llm.Tier  `json:"tier"`
	Thinking       string    `json:"thinking"`
	Usage          llm.Usage `json:"usage"`
	Status         string    `json:"status"`
	ElapsedSeconds float64   `json:"elapsed_seconds"`
}
type TokenStats struct {
	Input       int64    `json:"input_tokens"`
	Output      int64    `json:"output_tokens"`
	Cached      int64    `json:"cache_read_tokens"`
	UsageRounds int      `json:"usage_rounds"`
	CacheRounds int      `json:"cache_usage_rounds"`
	HitRate     *float64 `json:"cache_hit_rate"`
}

func sumUsage(rounds []ModelUsage) TokenStats {
	var t TokenStats
	var cacheInput int64
	for _, r := range rounds {
		if r.Usage.Reported {
			t.UsageRounds++
			t.Input += r.Usage.InputTokens
			t.Output += r.Usage.OutputTokens
		}
		if r.Usage.CacheReported {
			t.CacheRounds++
			t.Cached += r.Usage.CacheReadTokens
			cacheInput += r.Usage.InputTokens
		}
	}
	if cacheInput > 0 {
		rate := float64(t.Cached) / float64(cacheInput)
		t.HitRate = &rate
	}
	return t
}

func (d Delivery) Summary() contract.Object {
	r := d.Report
	out := contract.Object{"incident_id": r.IncidentID, "message_id": r.MessageID, "run_id": r.RunID, "conversation_id": r.ConversationID,
		"turn_seq": r.TurnSeq, "execution_status": r.ExecutionStatus, "answer_status": r.AnswerStatus, "evidence_status": r.EvidenceStatus,
		"delivery_status": r.DeliveryStatus, "elapsed_seconds": r.Elapsed}
	if d.Root != "" {
		for key, name := range map[string]string{"report_path": "report.md", "result_path": "result.json", "sources_path": "sources.json", "incident_evidence_path": "incident-evidence.json"} {
			out[key] = filepath.Join(d.Root, name)
		}
	}
	return out
}
func (r *investigation) emit(kind, role string, data contract.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, err := r.archive.Journal.Record(kind, role, data)
	if r.notify != nil && err == nil {
		var event archive.Event
		if contract.Decode(raw, &event) == nil {
			r.notify(event)
		}
	}
}
func (r *investigation) count(update func(*Counts)) {
	r.mu.Lock()
	update(&r.counts)
	r.mu.Unlock()
}
func (r *investigation) calcCards() []archive.CalcCard {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calcOrder) == 0 {
		return nil
	}
	cards := make([]archive.CalcCard, 0, len(r.calcOrder))
	for _, id := range r.calcOrder {
		if res, ok := r.calculations[id]; ok {
			cards = append(cards, res.Card())
		}
	}
	return cards
}
func (r *investigation) completeReport(narrative, status, reason, source string) (Delivery, memory.Saved) {
	answer := "completed"
	evidence := "checked"
	if status != "completed" || source == "program_partial" || (r.contextExhausted.Load() && !r.ready()) {
		answer = "partial"
	}
	calcCards := r.calcCards()
	taskGaps, requiredMissing := targetCoverageGaps(r.tasks)
	if len(r.result.Missing) > 0 || requiredMissing || len(taskGaps) > 0 || r.calcBlockReason != "" {
		evidence = "partial"
		if requiredMissing {
			answer = "partial"
		}
	}
	if len(r.result.Cards) == 0 {
		if len(calcCards) > 0 {
			evidence = "checked"
		} else if r.calcBlockReason != "" {
			evidence = "partial"
		} else {
			evidence = "unchecked"
		}
	}
	if r.needsCalculation() || r.calcBlockReason != "" {
		answer, evidence = "partial", "partial"
	}
	if source == "program_clarification" {
		evidence = "not_required"
		answer = "clarification"
	}
	var current, historical = []archive.Meta{}, []archive.Meta{}
	for _, item := range r.archive.Index() {
		if item.Origin == nil {
			current = append(current, item)
		} else {
			historical = append(historical, item)
		}
	}
	r.counts.SourcesReceived = len(current)
	r.counts.ZeroWorker = r.counts.TasksExecuted == 0 && r.counts.DirectQueries > 0
	if r.result.Cards == nil {
		r.result.Cards = []archive.EvidenceCard{}
	}
	mode := contract.String(r.input["review_mode"])
	if mode == "" {
		mode = "program"
	}
	review := "program_checked"
	if mode == "focused" {
		review = "focused_completed"
		if source != "model" {
			review = "focused_incomplete"
		}
	}
	dispatch := "none"
	if r.counts.TasksExecuted > 0 {
		dispatch = "accepted"
	} else if r.counts.DirectQueries > 0 {
		dispatch = "direct"
	} else if r.counts.Rejections > 0 {
		dispatch = "blocked"
	}
	turn := r.admission.Turn
	limitations := append(append(append([]string{}, r.limits...), r.result.Conflicts...), r.result.Missing...)
	for _, g := range taskGaps {
		if !slices.Contains(limitations, g) {
			limitations = append(limitations, g)
		}
	}
	if r.needsCalculation() {
		limitations = append(limitations, "计算尚未完成，已取得的中间结果不能代替最终答案。")
	}
	if r.calcBlockReason != "" && !slices.Contains(limitations, r.calcBlockReason) {
		limitations = append(limitations, r.calcBlockReason)
	}
	report := Report{Runtime: "rcagent", RunID: turn.RunID, IncidentID: turn.IncidentID, ConversationID: turn.IncidentID, MessageID: turn.MessageID,
		TurnSeq: turn.Seq, ExecutionStatus: status, AnswerStatus: answer, AnswerSource: source, EvidenceStatus: evidence, DeliveryStatus: "delivered",
		RootCauseStatus: "unresolved", ReviewStatus: review, ReviewMode: mode, DispatchStatus: dispatch, StopReason: reason,
		BudgetLimited: strings.HasPrefix(reason, "budget_"), NarrativeBody: narrative, VerifiedEvidenceCards: r.result.Cards,
		CalculationCards: calcCards, Limitations: limitations, Sources: current, Historical: historical,
		TaskResults: append([]TaskResult{}, r.tasks...), Counts: r.counts, ModelRounds: append([]ModelUsage{}, r.usage...),
		TokenUsage: sumUsage(r.usage), DraftTokenUsage: sumUsage(slices.DeleteFunc(slices.Clone(r.usage), func(v ModelUsage) bool {
			return v.Role != "draft" && v.Role != "focused_review"
		})), Intent: r.card}
	report.Body = markdown(narrative, r.result.Cards, calcCards, report.Limitations) + interruptionOrigins(historical)
	refs := []contract.Object{}
	for _, p := range r.result.Cards {
		refs = append(refs, contract.Object{"source_id": p.SourceID, "pointer": p.Pointer, "minute": p.Timestamp, "purpose": p.Kind})
	}
	frame := contract.Object{"scope": r.scope, "intent_card": r.card, "minute": r.result.Minute, "metric": first(r.card.Metrics), "mode": "path"}
	if r.needsCalculation() || r.calcBlockReason != "" {
		answer, evidence = "partial", "partial"
	}
	if source == "program_clarification" {
		frame["clarify"] = narrative
	}
	pending := slices.Clone(report.Limitations)
	if r.needsCalculation() || r.calcBlockReason != "" {
		answer, evidence = "partial", "partial"
	}
	if source == "program_clarification" {
		pending = append(pending, narrative)
	}
	saved := memory.Saved{Frame: frame, Body: narrative, Pending: pending, Refs: memory.References(r.archive, r.service.Config),
		EvidenceRefs: refs, Checks: []contract.Object{}, Archive: r.archive.Root}
	return Delivery{report, r.archive.Root, turn.RunID, turn.IncidentID, turn.MessageID, status}, saved
}

func interruptionOrigins(sources []archive.Meta) string {
	var body strings.Builder
	for _, source := range sources {
		if source.Origin["interrupted"] != true {
			continue
		}
		if body.Len() == 0 {
			body.WriteString("\n\n## 中断轮次的证据来源\n\n")
		}
		fmt.Fprintf(&body, "- `%s` 来自运行 `%s`，第 %v 轮。\n",
			source.ID, contract.String(source.Origin["run_id"]), source.Origin["seq"])
	}
	return strings.TrimRight(body.String(), "\n")
}
func markdown(narrative string, cards []archive.EvidenceCard, calcCards []archive.CalcCard, limitations []string) string {
	if len(cards) == 0 && len(calcCards) == 0 && len(limitations) == 0 {
		return narrative
	}
	var body strings.Builder
	body.WriteString(narrative)
	if len(cards) > 0 {
		body.WriteString("\n\n## 核实数据卡片\n\n| 路径 | 指标与检查 | 时间 | 原值或核实结论 | 来源 |\n| --- | --- | --- | --- | --- |\n")
	}
	for _, p := range cards {
		path := p.Client
		if p.Server != "" {
			path += " → " + p.Server
		}
		at := p.TimeLabel
		if at == "" {
			at = fmt.Sprintf("%d–%d", p.Window.Start, p.Window.End)
		}
		fmt.Fprintf(&body, "| %s | %s · %s | %s | %s | %s `%s` |\n",
			md(path), md(p.Metric), md(p.Kind), md(at), md(strings.TrimSpace(fmt.Sprint(p.Value)+" "+p.Unit)), p.SourceID, md(p.Pointer))
	}
	if len(calcCards) > 0 {
		body.WriteString("\n\n## 计算结果卡片\n\n| 编号 | 操作 | 路径与指标 | 样本数 | 结果 | 公式与口径说明 | 来源引用 |\n| --- | --- | --- | --- | --- | --- | --- |\n")
		for _, c := range calcCards {
			subject := c.Path.Client
			if c.Path.Server != "" {
				if subject != "" {
					subject += " → " + c.Path.Server
				} else {
					subject = c.Path.Server
				}
			}
			if c.Metric != "" {
				if subject != "" {
					subject += " · " + c.Metric
				} else {
					subject = c.Metric
				}
			}
			samples := fmt.Sprintf("%d / %d", c.FilteredCount, c.RawCount)
			val := strings.TrimSpace(c.DisplayValue + " " + c.Unit)
			formula := c.Formula
			if c.CoverageNote != "" {
				formula += " (" + c.CoverageNote + ")"
			}
			refs := formatCalcRefs(c.References)
			fmt.Fprintf(&body, "| %s | %s | %s | %s | %s | %s | %s |\n",
				md(c.CalculationID), md(c.Operation), md(subject), md(samples), md(val), md(formula), md(refs))
		}
	}
	if len(limitations) > 0 {
		body.WriteString("\n\n## 证据范围与缺口\n\n")
		for _, limitation := range limitations {
			body.WriteString("- " + limitation + "\n")
		}
	}
	return strings.TrimRight(body.String(), "\n")
}
func formatCalcRefs(refs []archive.CalcRef) string {
	parts := make([]string, 0, len(refs))
	for _, r := range refs {
		switch r.Kind {
		case "calculation":
			parts = append(parts, r.CalculationID)
		case "excluded_sample":
			label := r.TimeLabel
			if label == "" {
				label = fmt.Sprint(r.Timestamp)
			}
			parts = append(parts, fmt.Sprintf("排除 %s=%v (%s `%s`)", label, r.Value, r.SourceID, r.Pointer))
		default:
			if r.SourceID != "" {
				parts = append(parts, fmt.Sprintf("%s `%s`", r.SourceID, r.Pointer))
			}
		}
	}
	return strings.Join(parts, "; ")
}
func md(s string) string { return strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ").Replace(s) }
func first(items []string) string {
	if len(items) > 0 {
		return items[0]
	}
	return ""
}

func (r *investigation) prepareArchive(b phaseBudget) error {
	if err := r.archive.Save("input.json", r.input); err != nil {
		return err
	}
	total, _ := b.total.Deadline()
	pull, _ := b.evidence.Deadline()
	write, _ := b.write.Deadline()
	r.runtime = contract.Object{"runtime": "rcagent", "run_id": r.admission.RunID, "profile": r.service.Config.Profile,
		"total_deadline": total, "evidence_deadline": pull, "generation_deadline": write,
		"fast_model": r.service.Config.Fast.Name, "strong_model": r.service.Config.Strong.Name,
		"fast_thinking": r.service.Config.Fast.Thinking, "strong_thinking": r.service.Config.Strong.Thinking}
	return r.archive.Save("runtime.json", r.runtime)
}
func (r *investigation) persist(d *Delivery, saved memory.Saved) error {
	if d.Report.Elapsed <= 0 {
		d.Report.Elapsed = time.Since(r.started).Seconds()
	}
	r.runtime["model_rounds"] = d.Report.ModelRounds
	files := []struct {
		name  string
		value any
	}{
		{"runtime.json", r.runtime},
		{"sources.json", d.Report.Sources},
		{"checks.json", r.result},
		{"incident-evidence.json", r.result},
		{"result.json", d},
		{"return-receipt.json", merge(d.Summary(), contract.Object{"body": d.Report.Body})},
		{"response-completed.json", contract.Object{"elapsed_seconds": d.Report.Elapsed, "within_300_seconds": d.Report.Elapsed <= 300, "meaning": "run prepared for delivery"}},
	}
	for _, file := range files {
		if err := r.archive.Save(file.name, file.value); err != nil {
			return err
		}
	}
	if err := r.archive.SaveText("report.md", d.Report.Body+"\n"); err != nil {
		return err
	}
	r.emit("token_usage", "system", contract.Object{"usage": d.Report.TokenUsage, "draft_usage": d.Report.DraftTokenUsage, "model_rounds": d.Report.Counts.ModelRounds})
	r.emit("run_finished", "system", contract.Object{"status": d.ExecutionStatus, "answer_status": d.Report.AnswerStatus})
	return nil
}
func merge(a, b contract.Object) contract.Object {
	for k, v := range b {
		a[k] = v
	}
	return a
}
