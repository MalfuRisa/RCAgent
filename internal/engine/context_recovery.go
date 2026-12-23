package engine

import (
	"context"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

const maxContextRecoveries = 2

func (r *investigation) completeEvidenceStep(ctx context.Context, tier llm.Tier, stack *llm.Stack, role, progress, taskID, partialPath string) (llm.Response, error) {
	request := stack.Request(role, progress, true)
	answer, err := r.Complete(ctx, tier, request)
	if !llm.IsInputOverflow(err) {
		return answer, err
	}
	before, beforeErr := r.evidenceRequestSize(tier, request)
	r.emit("model_context_overflow", role, contextEvent(taskID, tier, before, answer.Usage))

	// One admission covers the two possible resends of this role step.
	claimed := false
	reason := ""
	for _, strategy := range []string{"source_cards", "summary"} {
		if ctx.Err() != nil || beforeErr != nil {
			break
		}
		var projection llm.Stack
		if strategy == "source_cards" {
			projection = stack.LocalProjectionWithFacts(r.archive.CanRead)
		} else {
			projection, reason = r.summarizeForRecovery(ctx, stack, claimed)
			if reason != "" {
				break
			}
		}
		small := projection.Request(role, projectedProgress(&projection, progress), true)
		after, afterErr := r.evidenceRequestSize(tier, small)
		shrank := afterErr == nil && after.SmallerThan(before)
		details := contract.Object{"task_id": taskID, "tier": tier, "strategy": strategy, "before": before, "after": after, "shrank": shrank}
		r.emit("model_context_projection", role, details)
		if !shrank {
			reason = "insufficient_reduction"
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if strategy == "source_cards" && !r.claimContextRecovery() {
			reason = "turn_limit"
			break
		}
		claimed, reason = true, ""
		if answer.Text != "" {
			_ = r.archive.SaveText(partialPath, answer.Text)
		}
		if ctx.Err() != nil {
			break
		}
		r.emit("model_context_recovery_started", role, details)
		*stack = projection
		answer, err = r.Complete(ctx, tier, small)
		status := recoveryStatus(ctx.Err(), err)
		details = contextEvent(taskID, tier, after, answer.Usage)
		details["strategy"], details["status"] = strategy, status
		r.emit("model_context_recovery_finished", role, details)
		if status != "overflow" {
			if ctx.Err() != nil {
				return answer, ctx.Err()
			}
			if err != nil {
				r.contextExhausted.Store(true)
			}
			return answer, err
		}
		r.emit("model_context_overflow", role, details)
		before = after
	}
	if ctx.Err() != nil {
		return answer, ctx.Err()
	}
	r.contextExhausted.Store(true)
	if beforeErr != nil {
		reason = "request_size_unavailable"
	}
	if reason != "" {
		r.emit("model_context_recovery_skipped", role, contract.Object{"task_id": taskID, "tier": tier, "request_size": before, "reason": reason})
	}
	return answer, err
}

func (r *investigation) summarizeForRecovery(parent context.Context, stack *llm.Stack, claimed bool) (llm.Stack, string) {
	if !stack.HasHistory() {
		return llm.Stack{}, "insufficient_reduction"
	}
	ctx, cancel, ok := llm.SummaryContext(parent)
	if !ok {
		return llm.Stack{}, "stage_budget"
	}
	defer cancel()
	if !claimed && !r.claimContextRecovery() {
		return llm.Stack{}, "turn_limit"
	}
	projection, ok := stack.SummaryProjection(ctx, r, r.archive.CanRead, false)
	if !ok {
		return llm.Stack{}, "summary_unavailable"
	}
	return projection, ""
}

func recoveryStatus(phaseErr, err error) string {
	switch {
	case phaseErr != nil:
		return "phase_ended"
	case llm.IsInputOverflow(err):
		return "overflow"
	case err != nil:
		return "failed"
	default:
		return "recovered"
	}
}

func (r *investigation) compactEvidence(ctx context.Context, tier llm.Tier, stack *llm.Stack, role, progress, taskID string) {
	measure := func(view *llm.Stack) (llm.RequestSize, error) {
		return r.evidenceRequestSize(tier, view.Request(role, projectedProgress(view, progress), true))
	}
	compacted, mode := stack.Compact(ctx, r, r.archive.CanRead, r.service.Config.ContextTokens, measure)
	r.emit("context_compacted", role, contract.Object{"task_id": taskID, "compacted": compacted, "mode": mode, "summary": mode == "summary"})
}

// Re-evaluate detached progress after the projected history has been rebuilt.
func projectedProgress(view *llm.Stack, progress string) string {
	var o contract.Object
	if contract.Decode([]byte(progress), &o) != nil || o["verified_facts_delta"] == nil {
		return progress
	}
	ids := view.VisibleFactIDs()
	var remaining []any
	for _, f := range contract.List(o["verified_facts_delta"]) {
		if !ids[contract.String(contract.Map(f)["fact_id"])] {
			remaining = append(remaining, f)
		}
	}
	if len(remaining) == 0 {
		delete(o, "verified_facts_delta")
	} else {
		o["verified_facts_delta"] = remaining
	}
	b, err := contract.JSON(o)
	if err != nil {
		return progress
	}
	return string(b)
}

func (r *investigation) evidenceRequestSize(tier llm.Tier, request llm.Request) (llm.RequestSize, error) {
	model := r.service.Config.Fast
	if tier == llm.Strong {
		model = r.service.Config.Strong
	}
	return llm.EstimateRequest(model, request, r.service.Config.OutputReserve)
}

func contextEvent(taskID string, tier llm.Tier, size llm.RequestSize, usage llm.Usage) contract.Object {
	event := contract.Object{"task_id": taskID, "tier": tier, "request_size": size, "actual_input_tokens": nil}
	if usage.Reported {
		event["actual_input_tokens"] = usage.InputTokens
	}
	return event
}

func (r *investigation) claimContextRecovery() bool {
	for count := r.contextRecoveries.Load(); count < maxContextRecoveries; count = r.contextRecoveries.Load() {
		if r.contextRecoveries.CompareAndSwap(count, count+1) {
			return true
		}
	}
	return false
}
