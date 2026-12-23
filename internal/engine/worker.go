package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type workerCall struct {
	prepared *mcp.Prepared
	name     string
	target   bool
}

func (r *investigation) worker(ctx context.Context, spec TaskSpec) (out TaskResult) {
	out = TaskResult{Spec: spec, Status: "interrupted", Mode: spec.Mode, Sources: []string{}, Facts: []contract.Object{}}
	defer func() {
		r.commitTask(out)
		_ = r.archive.Save("tasks/"+spec.ID+".json", out)
		r.emit("task_finished", "worker", out.view())
	}()
	select {
	case <-ctx.Done():
		return out
	case r.service.workers <- struct{}{}:
	}
	defer func() { <-r.service.workers }()
	if !spec.LocalOnly {
		if err := r.mcp.Start(spec.ID); err != nil {
			out.Error = err.Error()
			return out
		}
		defer r.mcp.Finish(spec.ID)
	}
	r.count(func(c *Counts) { c.TasksExecuted++ })
	r.emit("task_started", "worker", contract.Object{"task_id": spec.ID, "family": spec.Family, "local_only": spec.LocalOnly})
	tools := workerLocalTools(spec.Mode)
	if !spec.LocalOnly {
		for _, remote := range r.mcp.TaskTools(spec.ID) {
			tools = append(tools, llm.Tool{Type: "function", Function: llm.Definition{Name: remote.Name, Description: remote.Description, Parameters: remote.InputSchema}})
		}
	}
	stack := llm.NewStack(workerRules, workerContext(spec, r.card.Metrics), tools)
	workerRec := r.newRoleReconciler("worker", spec)
	stack.SetReconciler(workerRec)
	tier, blocked, remoteCalls := llm.Fast, 0, 0
	partialPath := "tasks/" + spec.ID + "-partial.md"
	for round := 0; round < 7 && ctx.Err() == nil; round++ {
		answer, err := r.completeEvidenceStep(ctx, tier, stack, "worker", r.workerProgressForStack(stack, spec, out), spec.ID, partialPath)
		if err != nil {
			out.Error = err.Error()
			if answer.Text != "" {
				_ = r.archive.SaveText(partialPath, answer.Text)
			}
			if llm.IsInputOverflow(err) && (len(out.Sources) > 0 || len(spec.SourceIDs) > 0) {
				out.Status, out.Assessment = "partial", "partial"
			}
			break
		}
		if len(answer.Calls) == 0 {
			if spec.Mode == "answer" {
				if done := r.tryTextAnswer(spec, &out, stack, answer, round, remoteCalls); done {
					return out
				}
				continue
			}
			_ = stack.Append(answer, nil)
			stack.Follow("还没有满足任务的目标工具回执。请使用本任务登记的查询。")
			continue
		}
		replies, sources, target, rejections, remoteUsed, submission := r.workerBatch(ctx, spec, answer.Calls, &out, round, remoteCalls)
		remoteCalls += remoteUsed
		for _, source := range sources {
			if !slices.Contains(out.Sources, source.ID) {
				out.Sources = append(out.Sources, source.ID)
			}
			out.Facts = append(out.Facts, projected(source))
			if source.Status == "ok" {
				out.Status = "ok"
			}
		}
		workerRec.spec.SourceIDs = append(slices.Clone(spec.SourceIDs), out.Sources...)
		if err = stack.Append(answer, replies); err != nil {
			out.Error = err.Error()
			break
		}
		if submission != nil {
			return out
		}
		if ctx.Err() != nil {
			break
		}
		if target && spec.Mode == "first_result" {
			out.Mode = "facts"
			out.TargetResults, out.Missing, out.Assessment = evaluateFirstResult(spec, sources)
			if out.Status != "ok" {
				out.Status = "partial"
			}
			r.count(func(c *Counts) { c.FactHandoffs++ })
			return out
		}
		if rejections > 0 {
			blocked++
		} else {
			blocked = 0
		}
		if tier == llm.Fast && blocked >= 2 {
			tier, blocked = llm.Strong, 0
			r.escalate("worker", "two_consecutive_rejections")
			stack = llm.NewStack(workerRules, workerContext(spec, r.card.Metrics), tools)
			stack.SetReconciler(workerRec)
			if consolidated := workerRec.Consolidate(); len(consolidated.FactIDs) > 0 {
				stack.AppendSystemFacts(consolidated.Card, consolidated.FactIDs)
			}
		}
		if stack.NeedsCompaction(r.service.Config.ContextTokens, r.service.Config.OutputReserve, answer.Usage) {
			r.compactEvidence(ctx, tier, stack, "worker", r.workerProgressForStack(stack, spec, out), spec.ID)
		}
	}
	if ctx.Err() != nil {
		out.Status = "interrupted"
		if len(out.Sources) > 0 || len(out.Evidence) > 0 {
			out.Assessment = "partial"
		} else {
			out.Assessment = "failed"
		}
	} else if out.Assessment == "" {
		if len(out.Sources) == 0 && len(out.Evidence) == 0 {
			out.Status, out.Assessment = "blocked", "failed"
		} else {
			out.Assessment = "partial"
		}
	}
	return out
}

func (r *investigation) taskVisibleLookup(spec TaskSpec, own []string) func(string) bool {
	return func(id string) bool {
		return slices.Contains(spec.SourceIDs, id) || slices.Contains(own, id)
	}
}

func (r *investigation) taskVisibleSources(spec TaskSpec, own []string) []archive.Source {
	seen := map[string]bool{}
	var out []archive.Source
	for _, id := range append(slices.Clone(spec.SourceIDs), own...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if src, ok := r.archive.Get(id); ok {
			out = append(out, src)
		}
	}
	return out
}

func (r *investigation) tryTextAnswer(spec TaskSpec, out *TaskResult, stack *llm.Stack, answer llm.Response, round, remoteCalls int) bool {
	var sub WorkerSubmission
	if answer.Text != "" && contract.Decode([]byte(strings.TrimSpace(answer.Text)), &sub) == nil && (len(sub.Findings) > 0 || len(sub.Evidence) > 0 || sub.Escalate) {
		settled, reply := r.settleAnswer(spec, out, sub, round, remoteCalls)
		if settled {
			return true
		}
		_ = stack.Append(answer, nil)
		stack.Follow(contract.String(reply["error"]) + " " + contract.String(reply["hint"]))
		return false
	}
	// Legacy text answer without structured submission: only accept if there is
	// verified target coverage from fetched sources and no structured gap remains.
	if answer.Text != "" && len(out.Sources) > 0 && len(spec.Targets) > 0 {
		_, missing, assessment := evaluateTargetsAgainstSources(spec, r.taskVisibleSources(spec, out.Sources), nil)
		if assessment == "complete" {
			out.Status, out.Assessment, out.Mode, out.Note = "ok", "complete", "worker_note", answer.Text
			out.TargetResults, _, _ = evaluateTargetsAgainstSources(spec, r.taskVisibleSources(spec, out.Sources), nil)
			r.count(func(c *Counts) { c.WorkerSummaries++ })
			return true
		}
		if round >= 6 || !canFetchMissingLocally(spec, nil) {
			out.Status, out.Assessment, out.Mode, out.Note, out.Missing = "partial", "partial", "worker_note", answer.Text, missing
			if spec.LocalOnly {
				out.Assessment = "escalate"
			}
			return true
		}
	}
	if round >= 6 {
		if spec.LocalOnly {
			out.Status, out.Assessment = "ok", "escalate"
			out.Missing = append(out.Missing, "本地证据不足以完成研判，需 Planner 补充授权范围或取证")
		} else {
			out.Status, out.Assessment = "blocked", "failed"
		}
		return true
	}
	_ = stack.Append(answer, nil)
	stack.Follow("请调用 submit_answer 提交包含 source_id 和 pointer 的结构化研判，或在授权范围内补查缺失数据。")
	return false
}

func (r *investigation) settleAnswer(spec TaskSpec, out *TaskResult, sub WorkerSubmission, round, remoteCalls int) (bool, contract.Object) {
	visible := func(id string) (archive.Source, bool) {
		if allow := r.taskVisibleLookup(spec, out.Sources); allow != nil && !allow(id) {
			return archive.Source{}, false
		}
		return r.archive.Get(id)
	}
	verified, evErrors := verifySubmission(sub, visible)

	visibleSources := r.taskVisibleSources(spec, out.Sources)
	results, gaps, assessment := evaluateTargetsAgainstSources(spec, visibleSources, verified)
	allMissing := append(slices.Clone(gaps), sub.Missing...)
	allMissing = append(allMissing, evErrors...)

	if sub.Escalate {
		out.Assessment = "escalate"
		out.Status = "ok"
		if len(verified) == 0 && len(out.Sources) == 0 {
			out.Status = "partial"
		}
		out.Mode, out.TargetResults, out.Findings, out.Evidence, out.Missing, out.NextAction =
			"worker_note", results, sub.Findings, verified, allMissing, sub.NextAction
		out.Note = strings.Join(sub.Findings, "\n")
		r.count(func(c *Counts) { c.WorkerSummaries++ })
		return true, contract.Object{"status": "accepted", "assessment": out.Assessment}
	}

	if len(evErrors) > 0 && len(verified) == 0 && round < 6 && !spec.LocalOnly {
		return false, failure("invalid_evidence_reference", strings.Join(evErrors, "; "))
	}

	if assessment == "complete" && len(verified) > 0 {
		out.Status, out.Assessment, out.Mode = "ok", "complete", "worker_note"
		out.TargetResults, out.Findings, out.Evidence, out.Missing, out.NextAction =
			results, sub.Findings, verified, sub.Missing, sub.NextAction
		out.Note = strings.Join(sub.Findings, "\n")
		r.count(func(c *Counts) {
			c.WorkerSummaries++
			if remoteCalls == 0 {
				c.EvidenceReuseTasks++
			}
		})
		return true, contract.Object{"status": "accepted", "assessment": "complete"}
	}

	if canFetchMissingLocally(spec, results) && round < 6 {
		return false, contract.Object{
			"status": "incomplete",
			"code":   "missing_target_evidence",
			"error":  strings.Join(allMissing, "; "),
			"hint":   "当前任务范围允许补查缺失指标或样本，请补查后重新调用 submit_answer；若无法补查请设 escalate=true。",
		}
	}

	// LocalOnly or exhausted/blocked: escalate when scope change is needed, else partial/failed.
	out.Mode, out.TargetResults, out.Findings, out.Evidence, out.Missing, out.NextAction =
		"worker_note", results, sub.Findings, verified, allMissing, sub.NextAction
	out.Note = strings.Join(sub.Findings, "\n")
	if assessment == "escalate" || (spec.LocalOnly && hasMissingTarget(results)) {
		out.Status, out.Assessment = "ok", "escalate"
	} else if len(verified) > 0 || len(out.Sources) > 0 {
		out.Status, out.Assessment = "partial", "partial"
	} else {
		out.Status, out.Assessment = "blocked", "failed"
	}
	r.count(func(c *Counts) { c.WorkerSummaries++ })
	return true, contract.Object{"status": "accepted", "assessment": out.Assessment}
}

func hasMissingTarget(results []TargetResult) bool {
	for _, tr := range results {
		if tr.Status == "missing" || tr.Status == "not_authorized" {
			return true
		}
	}
	return false
}

func workerContext(spec TaskSpec, metrics []string) string {
	payload, _ := contract.JSON(contract.Object{"assignment": spec, "requested_metrics": metrics,
		"notes": "使用工具 schema 中的指标键、client/server 和 time.start/time.end。按 task 的原始命名传参。"})
	return string(payload)
}
func workerProgress(out TaskResult) string {
	payload, _ := contract.JSON(contract.Object{"stage": "evidence", "recent_facts": out.Facts[max(0, len(out.Facts)-4):],
		"task_id": out.Spec.ID})
	return string(payload)
}

func (r *investigation) workerProgressForStack(stack *llm.Stack, spec TaskSpec, out TaskResult) string {
	inHistory := map[string]bool{}
	if stack != nil {
		for _, msg := range stack.Request("", "", true).Messages {
			if msg.Role != "tool" {
				continue
			}
			var obj contract.Object
			if contract.Decode([]byte(msg.Content), &obj) == nil {
				if id := contract.String(obj["source_id"]); id != "" {
					inHistory[id] = true
				}
			}
		}
	}
	var unseen []contract.Object
	for _, f := range out.Facts[max(0, len(out.Facts)-4):] {
		if id := contract.String(f["source_id"]); id != "" && inHistory[id] {
			continue
		}
		unseen = append(unseen, f)
	}
	prog := contract.Object{"stage": "evidence", "task_id": out.Spec.ID}
	if len(unseen) > 0 {
		prog["recent_facts"] = unseen
	}
	spec.SourceIDs = append(slices.Clone(spec.SourceIDs), out.Sources...)
	if delta := r.deltaVerifiedFacts(stack, "worker", spec); len(delta) > 0 {
		prog["verified_facts_delta"] = delta
	}
	payload, _ := contract.JSON(prog)
	return string(payload)
}

func (r *investigation) workerBatch(ctx context.Context, spec TaskSpec, calls []llm.Call, outState *TaskResult, round, priorRemoteCalls int) ([]llm.Message, []archive.Source, bool, int, int, *WorkerSubmission) {
	replies := make([]contract.Object, len(calls))
	plans := make([]workerCall, len(calls))
	budget := archive.NewReadBudget(r.service.Config.ReadChars)
	rejections, remoteUsed := 0, 0
	var settledSubmission *WorkerSubmission
	visible := r.taskVisibleLookup(spec, outState.Sources)
	pendingSubmit := -1
	for index, call := range calls {
		name := call.Function.Name
		args, err := arguments(call)
		if err != nil || args == nil {
			replies[index] = failure("invalid_arguments", "参数必须是 JSON 对象。")
			rejections++
			continue
		}
		if name == "submit_answer" && spec.Mode == "answer" {
			pendingSubmit = index
			continue
		}
		if local, ok := r.localScoped(name, args, budget, visible); ok {
			replies[index] = local
			continue
		}
		if spec.LocalOnly {
			replies[index] = failure("local_only_task", "当前任务仅允许本地回读与 submit_answer，不能调用远程工具。")
			rejections++
			continue
		}
		if name == "insights_metric_history" && spec.Family == mcp.Business {
			client, server := contract.String(args["client"]), contract.String(args["server"])
			unknownClient := client != "" && !intent.KnownName(r.input.Question(), client, spec.Client, r.scope.Resource)
			unknownServer := server != "" && !intent.KnownName(r.input.Question(), server, spec.Servers...)
			if unknownClient || unknownServer || (spec.Client != "" && client != spec.Client) || (len(spec.Servers) > 0 && !slices.Contains(spec.Servers, server)) {
				replies[index] = failure("business_scope_required", "分钟查询须使用已确认的有向路径。")
				rejections++
				continue
			}
		}
		p, err := r.mcp.Prepare(spec.ID, name, args)
		if err != nil {
			replies[index] = failure("parameter_review_rejected", err.Error())
			rejections++
			continue
		}
		plans[index] = workerCall{p, name, slices.Contains(spec.Tools, name)}
	}
	results := make([]archive.Source, len(calls))
	var wg sync.WaitGroup
	target := false
	for index, call := range plans {
		if call.prepared == nil {
			continue
		}
		remoteUsed++
		target = target || call.target
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := r.fetch(ctx, spec.ID, "worker", call.name, call.prepared)
			if err != nil {
				replies[index] = failure("tool_unavailable", err.Error())
				return
			}
			replies[index], results[index] = projected(value), value
		}()
	}
	wg.Wait()
	if pendingSubmit >= 0 {
		for _, res := range results {
			if res.ID != "" && !slices.Contains(outState.Sources, res.ID) {
				outState.Sources = append(outState.Sources, res.ID)
			}
		}
		args, _ := arguments(calls[pendingSubmit])
		var sub WorkerSubmission
		raw, _ := contract.JSON(args)
		if err := contract.Decode(raw, &sub); err != nil {
			replies[pendingSubmit] = failure("invalid_arguments", err.Error())
			rejections++
		} else {
			settled, reply := r.settleAnswer(spec, outState, sub, round, priorRemoteCalls+remoteUsed)
			replies[pendingSubmit] = reply
			if settled {
				settledSubmission = &sub
			} else {
				rejections++
			}
		}
	}
	sources := []archive.Source{}
	out := make([]llm.Message, len(calls))
	for i, call := range calls {
		out[i] = receipt(call, replies[i])
		if results[i].ID != "" {
			sources = append(sources, results[i])
		}
	}
	if rejections > 0 {
		r.count(func(c *Counts) { c.Rejections += rejections })
		r.emit("parameter_review_rejected", "worker", contract.Object{"task_id": spec.ID, "rejections": rejections})
	}
	return out, sources, target, rejections, remoteUsed, settledSubmission
}

func (r *investigation) fetch(ctx context.Context, id, role, name string, p *mcp.Prepared) (archive.Source, error) {
	args := p.Arguments()
	refresh := r.card.WindowAction == "refresh"
	if !refresh {
		if source := r.recoveredResult(p.Family(), name, args); source.ID != "" {
			if err := r.mcp.UseLocalResult(ctx, p); err != nil {
				return archive.Source{}, err
			}
			r.count(func(c *Counts) { c.LogicalQueries++; c.HistoryHits++ })
			r.emit("interrupted_query_reused", role, contract.Object{"task_id": id, "tool": name, "source_id": source.ID,
				"origin_run_id": source.Origin["run_id"], "mcp_call_started": false})
			return source, nil
		}
	}
	encoded, _ := contract.JSON(args)
	cacheKey := string(p.Family()) + "/" + name + "/" + string(encoded)
	if !refresh && p.Family() == mcp.Business && (name == "insights_catalog" || name == "insights_status") {
		r.mu.Lock()
		hit := r.cache[cacheKey]
		r.mu.Unlock()
		if hit.ID != "" {
			if err := r.mcp.UseLocalResult(ctx, p); err != nil {
				return archive.Source{}, err
			}
			r.count(func(c *Counts) { c.LogicalQueries++ })
			r.emit("preparation_cache_hit", role, contract.Object{"source_id": hit.ID, "tool": name})
			return hit.Clone(), nil
		}
	}
	if isCoalescible(p.Family(), name) {
		return r.fetchCoalesced(ctx, id, role, name, p)
	}
	release, slotErr := r.mcp.AcquireSlot(ctx)
	if slotErr != nil {
		return archive.Source{}, slotErr
	}
	defer release()
	r.count(func(c *Counts) {
		c.LogicalQueries++
		if peak := r.mcp.PeakSlots(); peak > c.PeakToolSlots {
			c.PeakToolSlots = peak
		}
	})
	queryID := ""
	raw, err := r.mcp.SendClaimed(ctx, p, func(outboundID string) {
		queryID = outboundID
		r.recordOutboundStarted(id, role, name, p.Family(), queryID)
	})
	source, finErr := r.finalizeFetchedSource(ctx, id, role, name, p, queryID, raw, err)
	if finErr != nil {
		return source, finErr
	}
	if source.Status == "ok" && p.Family() == mcp.Business && (name == "insights_catalog" || name == "insights_status") {
		r.mu.Lock()
		r.cache[cacheKey] = source.Clone()
		r.mu.Unlock()
	}
	return source, nil
}

func (r *investigation) recordOutboundStarted(id, role, name string, family mcp.Family, queryID string) {
	r.count(func(c *Counts) {
		c.MCPCalls++
		c.OutboundQueries++
		if mcp.IsData(family, name) {
			if family == mcp.Business {
				c.BusinessCalls++
			} else {
				c.NativeCalls++
			}
		}
	})
	r.emit("mcp_call_started", role, contract.Object{"task_id": id, "tool": name, "family": family, "query_id": queryID})
}

func (r *investigation) finalizeFetchedSource(ctx context.Context, id, role, name string, p *mcp.Prepared, queryID string, raw json.RawMessage, err error) (archive.Source, error) {
	if queryID == "" && err != nil {
		return archive.Source{}, err
	}
	status, cancelReason := r.queryCancellation(err)
	if cancelReason != "" {
		raw, _ = contract.JSON(contract.Object{"isError": true, "status": status, "query_id": queryID, "cancel_reason": cancelReason})
	} else if err != nil {
		status = "error"
		raw, _ = contract.JSON(contract.Object{"error": err.Error(), "isError": true})
	} else if len(raw) == 0 || !json.Valid(raw) {
		status = "error"
		raw = json.RawMessage(`{"error":"invalid JSON response","isError":true}`)
	} else if mcp.IsError(raw) {
		status = "error"
	}
	args := p.Arguments()
	meta := archive.Meta{Family: string(p.Family()), Tool: name, Status: status, QueryID: queryID, CancelReason: cancelReason,
		Arguments: args, Context: r.sourceContext(p.Family())}
	source, storeErr := r.storeAndCommitSource(ctx, role, meta, raw)
	if storeErr != nil {
		r.emit("source_archive_failed", role, contract.Object{"task_id": id, "tool": name, "error": storeErr.Error()})
		return source, errors.Join(err, storeErr)
	}
	if status == "ok" && p.Family() == mcp.Native {
		r.mcp.RecordNative(id, source.ID, name, args, source.Raw)
	}
	event := contract.Object{"task_id": id, "tool": name, "source_id": source.ID, "status": status, "query_id": queryID}
	if cancelReason != "" {
		event["cancel_reason"] = cancelReason
	}
	r.emit("tool_result", role, event)
	return source, nil
}

func (r *investigation) queryCancellation(err error) (status, reason string) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		switch {
		case errors.Is(r.export.Err(), context.Canceled):
			return "cancelled_by_user", "user_cancelled"
		case errors.Is(r.evidence.Err(), context.DeadlineExceeded) && r.export.Err() == nil:
			return "cancelled_by_budget", "budget_investigation"
		}
	}
	return "ok", ""
}
func (r *investigation) sourceContext(family mcp.Family) contract.Object {
	endpoint := r.service.Config.Native
	if family == mcp.Business {
		endpoint = r.service.Config.Business
	}
	return contract.Object{"mcp_url": endpoint.URL, "configured_backend": endpoint.Backend, "server_identity": r.mcp.Identity(family)}
}
func (r *investigation) commitTask(out TaskResult) {
	if r.service == nil || r.service.Memory == nil || out.Spec.ID == "" {
		return
	}
	specJSON, _ := r.archive.Redact.JSON(out.Spec)
	resultJSON, _ := r.archive.Redact.JSON(out)
	var refs []memory.TaskSourceRef
	seen := map[string]bool{}
	for _, id := range append(slices.Clone(out.Spec.SourceIDs), out.Sources...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		origin := r.admission.RunID
		if src, ok := r.archive.Get(id); ok {
			if prev := contract.String(src.Origin["run_id"]); prev != "" {
				origin = prev
			}
		}
		refs = append(refs, memory.TaskSourceRef{SourceID: id, OriginRunID: origin})
	}
	base := r.export
	if base == nil {
		base = context.Background()
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
	defer cancel()
	err := r.service.Memory.CommitTask(commitCtx, r.admission.Turn, memory.TaskRecord{
		TaskID: out.Spec.ID, Family: string(out.Spec.Family), ReturnMode: out.Spec.Mode,
		Status: out.Status, Assessment: out.Assessment, Spec: specJSON, Result: resultJSON, Sources: refs,
	})
	if err != nil {
		r.emit("task_commit_failed", "worker", contract.Object{"task_id": out.Spec.ID, "error": err.Error()})
	}
}

func projected(s archive.Source) contract.Object {
	if fact := archive.StageFact(s); fact != nil {
		return fact
	}
	text := []rune(string(s.Raw))
	return contract.Object{"source_id": s.ID, "status": s.Status, "tool": s.Tool, "preview": string(text[:min(len(text), 5200)]),
		"truncated": len(text) > 5200, "read_entry": contract.Object{"source_id": s.ID, "pointer": ""}}
}
