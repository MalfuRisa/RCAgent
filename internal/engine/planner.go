package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

const plannerLimit = 14

type approved struct {
	task   *TaskSpec
	direct *directQuery
}

func (r *investigation) plan() {
	consecutive := 0
	for round := 0; round < plannerLimit && r.evidence.Err() == nil; round++ {
		response, err := r.completeEvidenceStep(r.evidence, r.tier, r.stack, "planner", r.progress(), "", "planner-partial.md")
		if err != nil {
			if response.Text != "" {
				_ = r.archive.SaveText("planner-partial.md", response.Text)
			}
			r.applyFailure(err)
			return
		}
		if len(response.Calls) == 0 {
			if r.canClose() {
				return
			}
			_ = r.stack.Append(response, nil)
			if r.needsCalculation() {
				r.stack.Follow("当前问题需要基于已归档数据进行本地计算或口径校验，请调用 calculate 完成计算或确认缺失后结案。")
			} else {
				r.stack.Follow("必答项仍有缺口。请按缺口提供合法派工或说明取证失败。")
			}
			continue
		}
		replies, rejections, closed := r.plannerBatch(response.Calls)
		if err = r.stack.Append(response, replies); err != nil {
			r.applyFailure(err)
			return
		}
		if closed {
			return
		}
		r.updateEvidence()
		if r.card.Kind != intent.Open && !r.card.CalculationRequired && r.ready() && r.canClose() {
			return
		}
		if rejections > 0 {
			consecutive++
		} else {
			consecutive = 0
		}
		if r.tier == llm.Fast && (consecutive >= 2 || len(r.result.Conflicts) > 0 || r.mixedEvidence()) {
			reason := "two_consecutive_rejections"
			if r.mixedEvidence() {
				reason = "cross_source_correlation"
			} else if len(r.result.Conflicts) > 0 {
				reason = "conflicting_source_values"
			}
			r.escalate("planner", reason)
			rec := r.newRoleReconciler("planner", TaskSpec{})
			r.stack = llm.NewStack(plannerRules, r.taskContext(), plannerTools())
			r.stack.SetReconciler(rec)
			if consolidated := rec.Consolidate(); len(consolidated.FactIDs) > 0 {
				r.stack.AppendSystemFacts(consolidated.Card, consolidated.FactIDs)
			}
			consecutive = 0
		}
		if r.stack.NeedsCompaction(r.service.Config.ContextTokens, r.service.Config.OutputReserve, response.Usage) {
			r.compactEvidence(r.evidence, r.tier, r.stack, "planner", r.progress(), "")
		}
	}
	if r.evidence.Err() == nil {
		r.limits = append(r.limits, "主控已用完本轮检查次数，保留当前证据和待查项。")
	}
}

func (r *investigation) mixedEvidence() bool {
	return r.counts.NativeCalls > 0 && r.counts.BusinessCalls > 0
}
func (r *investigation) progress() string {
	definitions := contract.Object{}
	for _, family := range []mcp.Family{mcp.Business, mcp.Native} {
		tools := []string{}
		for name := range r.mcp.Definitions(family) {
			tools = append(tools, name)
		}
		slices.Sort(tools)
		definitions[string(family)] = tools
	}
	prog := contract.Object{"stage": "plan", "tools_by_family": definitions, "checks": r.result.Checks,
		"missing": r.result.Missing, "conflicts": r.result.Conflicts, "facts": r.compactFacts(r.stack),
		"known_servers": r.allowedServers(), "can_close": r.canClose(), "seed_pending": r.seedPending()}
	if cards := r.calcCards(); len(cards) > 0 {
		prog["calculations"] = cards
	}
	if r.calcBlockReason != "" {
		prog["calculation_blocked"] = r.calcBlockReason
	}
	if delta := r.deltaVerifiedFacts(r.stack, "planner", TaskSpec{}); len(delta) > 0 {
		prog["verified_facts_delta"] = delta
	}
	payload, _ := contract.JSON(prog)
	return string(payload)
}
func (r *investigation) seedPending() bool {
	if r.counts.TasksExecuted == 0 && r.counts.DirectQueries == 0 {
		return true
	}
	for _, s := range r.archive.Index() {
		if s.Status == "ok" && mcp.IsData(mcp.Family(s.Family), s.Tool) {
			return false
		}
	}
	return true
}
func (r *investigation) plannerBatch(calls []llm.Call) ([]llm.Message, int, bool) {
	replies := make([]contract.Object, len(calls))
	plans := make([]approved, len(calls))
	validated := 0
	rejections := 0
	closed := false
	budget := archive.NewReadBudget(r.service.Config.ReadChars)
	seed := r.seedPending()
	for i, call := range calls {
		name := call.Function.Name
		args, err := arguments(call)
		if err != nil || args == nil {
			replies[i] = failure("invalid_arguments", "参数必须是 JSON 对象。")
			rejections++
			continue
		}
		if local, ok := r.local(name, args, budget); ok {
			replies[i] = local
			continue
		}
		if name == "close_investigation" {
			if len(calls) == 1 && strings.TrimSpace(contract.String(args["reason"])) != "" && r.canClose() {
				closed = true
				replies[i] = contract.Object{"status": "accepted"}
			} else {
				replies[i] = failure("required_checks_pending", "结案须独立提交，先处理程序列出的缺口。")
				replies[i]["missing"] = r.result.Missing
				rejections++
			}
			continue
		}
		if seed && validated > 0 {
			replies[i] = failure("seed_gate", "首批只允许一项远程任务，等它结算后再展开。")
			rejections++
			continue
		}
		if validated >= r.service.Config.WorkerSlots && validated > 0 {
			replies[i] = failure("batch_limit", "本批任务已达到 Worker 并发上限。")
			rejections++
			continue
		}
		switch name {
		case "dispatch_business", "dispatch_native":
			r.count(func(c *Counts) { c.DispatchCalls++ })
			plans[i].task, err = r.authorize(mcp.Family(strings.TrimPrefix(name, "dispatch_")), args)
		case "query_business_metrics":
			if r.counts.DirectQueries > 0 {
				err = errors.New("同一轮的 Planner 直查已使用，请按缺口派工。")
			} else {
				plans[i].direct, err = r.authorizeDirect(args)
				for _, earlier := range plans[:i] {
					if earlier.direct != nil {
						err = errors.New("同批只接受一项直查。")
						break
					}
				}
			}
		default:
			err = fmt.Errorf("未登记的 Planner 工具 %q", name)
		}
		if err != nil {
			plans[i] = approved{}
			replies[i] = failure("parameter_review_rejected", err.Error())
			rejections++
			continue
		}
		validated++
	}
	var wg sync.WaitGroup
	var results = make([]*TaskResult, len(plans))
	for i, plan := range plans {
		if plan.task == nil && plan.direct == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if plan.direct != nil {
				replies[i] = r.sendDirect(plan.direct)
				return
			}
			ctx, finish := r.beginWorker(plan.task.ID)
			defer finish()
			result := r.worker(ctx, *plan.task)
			results[i] = &result
			replies[i] = result.view()
		}()
	}
	wg.Wait()
	for _, result := range results {
		if result != nil {
			r.tasks = append(r.tasks, *result)
		}
	}
	if rejections > 0 {
		r.count(func(c *Counts) { c.Rejections += rejections })
		r.emit("parameter_review_rejected", "planner", contract.Object{"rejections": rejections})
	}
	out := make([]llm.Message, len(calls))
	for i, call := range calls {
		out[i] = receipt(call, replies[i])
	}
	return out, rejections, closed
}
func (r *investigation) canClose() bool {
	_, requiredMissing := targetCoverageGaps(r.tasks)
	if requiredMissing {
		return false
	}
	if r.needsCalculation() {
		return false
	}
	if r.ready() {
		return true
	}
	if r.card.CalculationRequired && r.card.Kind == intent.Local && len(r.result.Missing) == 0 && len(r.result.Conflicts) == 0 {
		return true
	}
	if r.card.Kind != intent.Open {
		return false
	}
	if len(r.card.RequiredChecks) > 0 {
		if len(r.result.Checks) == 0 || len(r.result.Conflicts) > 0 {
			return false
		}
		for _, check := range r.result.Checks {
			if check.Status != "checked" {
				return false
			}
		}
	}
	for _, s := range r.archive.Index() {
		if s.Status == "ok" && mcp.IsData(mcp.Family(s.Family), s.Tool) {
			return true
		}
	}
	return false
}
