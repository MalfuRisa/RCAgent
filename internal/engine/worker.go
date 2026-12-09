package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

type workerCall struct {
	prepared *mcp.Prepared
	name     string
	target   bool
}

func (r *investigation) worker(spec TaskSpec) (out TaskResult) {
	out = TaskResult{Spec: spec, Status: "interrupted", Mode: spec.Mode, Sources: []string{}, Facts: []contract.Object{}}
	defer func() {
		_ = r.archive.Save("tasks/"+spec.ID+".json", out)
		r.emit("task_finished", "worker", out.view())
	}()
	select {
	case <-r.evidence.Done():
		return out
	case r.service.workers <- struct{}{}:
	}
	defer func() { <-r.service.workers }()
	if err := r.mcp.Start(spec.ID); err != nil {
		out.Error = err.Error()
		return out
	}
	defer r.mcp.Finish(spec.ID)
	r.count(func(c *Counts) { c.TasksExecuted++ })
	r.emit("task_started", "worker", contract.Object{"task_id": spec.ID, "family": spec.Family})
	tools := localTools()
	for _, remote := range r.mcp.TaskTools(spec.ID) {
		tools = append(tools, llm.Tool{Type: "function", Function: llm.Definition{Name: remote.Name, Description: remote.Description, Parameters: remote.InputSchema}})
	}
	stack := llm.NewStack(workerRules, workerContext(spec, r.card.Metrics), tools)
	tier, blocked := llm.Fast, 0
	partialPath := "tasks/" + spec.ID + "-partial.md"
	for round := 0; round < 7 && r.evidence.Err() == nil; round++ {
		answer, err := r.completeEvidenceStep(tier, stack, "worker", workerProgress(out), spec.ID, partialPath)
		if err != nil {
			out.Error = err.Error()
			if answer.Text != "" {
				_ = r.archive.SaveText(partialPath, answer.Text)
			}
			if llm.IsInputOverflow(err) && len(out.Sources) > 0 {
				out.Status = "partial"
			}
			break
		}
		if len(answer.Calls) == 0 {
			if spec.Mode == "answer" && len(out.Sources) > 0 && answer.Text != "" {
				out.Status, out.Mode, out.Note = "ok", "worker_note", answer.Text
				r.count(func(c *Counts) { c.WorkerSummaries++ })
				return out
			}
			_ = stack.Append(answer, nil)
			stack.Follow("还没有满足任务的目标工具回执。请使用本任务登记的查询。")
			continue
		}
		replies, sources, target, rejections := r.workerBatch(spec, answer.Calls)
		for _, source := range sources {
			if !slices.Contains(out.Sources, source.ID) {
				out.Sources = append(out.Sources, source.ID)
			}
			out.Facts = append(out.Facts, projected(source))
			if source.Status == "ok" {
				out.Status = "ok"
			}
		}
		if err = stack.Append(answer, replies); err != nil {
			out.Error = err.Error()
			break
		}
		if target && spec.Mode == "first_result" {
			out.Mode = "facts"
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
		}
		if stack.NeedsCompaction(r.service.Config.ContextTokens, r.service.Config.OutputReserve, answer.Usage) {
			r.compactEvidence(tier, stack, "worker", workerProgress(out), spec.ID)
		}
	}
	if r.evidence.Err() != nil {
		out.Status = "interrupted"
	} else if len(out.Sources) == 0 {
		out.Status = "blocked"
	}
	return out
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

func (r *investigation) workerBatch(spec TaskSpec, calls []llm.Call) ([]llm.Message, []archive.Source, bool, int) {
	replies := make([]contract.Object, len(calls))
	plans := make([]workerCall, len(calls))
	budget := archive.NewReadBudget(r.service.Config.ReadChars)
	rejections := 0
	for index, call := range calls {
		name := call.Function.Name
		args, err := arguments(call)
		if err != nil || args == nil {
			replies[index] = failure("invalid_arguments", "参数必须是 JSON 对象。")
			rejections++
			continue
		}
		if local, ok := r.local(name, args, budget); ok {
			replies[index] = local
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
		target = target || call.target
		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := r.fetch(r.evidence, spec.ID, "worker", call.name, call.prepared)
			if err != nil {
				replies[index] = failure("tool_unavailable", err.Error())
				return
			}
			replies[index], results[index] = projected(value), value
		}()
	}
	wg.Wait()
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
	return out, sources, target, rejections
}

func (r *investigation) fetch(ctx context.Context, id, role, name string, p *mcp.Prepared) (archive.Source, error) {
	args := p.Arguments()
	if source := r.recoveredResult(p.Family(), name, args); source.ID != "" {
		if err := r.mcp.UseLocalResult(ctx, p); err != nil {
			return archive.Source{}, err
		}
		r.count(func(c *Counts) { c.HistoryHits++ })
		r.emit("interrupted_query_reused", role, contract.Object{"task_id": id, "tool": name, "source_id": source.ID,
			"origin_run_id": source.Origin["run_id"], "mcp_call_started": false})
		return source, nil
	}
	encoded, _ := contract.JSON(args)
	cacheKey := string(p.Family()) + "/" + name + "/" + string(encoded)
	if p.Family() == mcp.Business && (name == "insights_catalog" || name == "insights_status") {
		r.mu.Lock()
		hit := r.cache[cacheKey]
		r.mu.Unlock()
		if hit.ID != "" {
			r.emit("preparation_cache_hit", role, contract.Object{"source_id": hit.ID, "tool": name})
			return hit, nil
		}
	}
	queryID := ""
	raw, err := r.mcp.Send(ctx, p, func(outboundID string) {
		queryID = outboundID
		r.count(func(c *Counts) {
			c.MCPCalls++
			if mcp.IsData(p.Family(), name) {
				if p.Family() == mcp.Business {
					c.BusinessCalls++
				} else {
					c.NativeCalls++
				}
			}
		})
		r.emit("mcp_call_started", role, contract.Object{"task_id": id, "tool": name, "family": p.Family(), "query_id": queryID})
	})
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
	meta := archive.Meta{Family: string(p.Family()), Tool: name, Status: status, QueryID: queryID, CancelReason: cancelReason,
		Arguments: args, Context: r.sourceContext(p.Family())}
	source, storeErr := r.archive.Store(meta, raw)
	if storeErr != nil {
		r.emit("source_archive_failed", role, contract.Object{"task_id": id, "tool": name, "error": storeErr.Error()})
		return source, errors.Join(err, storeErr)
	}
	r.commitReceipt(ctx, role, source)
	if status == "ok" && p.Family() == mcp.Native {
		r.mcp.RecordNative(id, source.ID, name, args, source.Raw)
	}
	if status == "ok" && p.Family() == mcp.Business && (name == "insights_catalog" || name == "insights_status") {
		r.mu.Lock()
		r.cache[cacheKey] = source
		r.mu.Unlock()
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
func projected(s archive.Source) contract.Object {
	if fact := archive.StageFact(s); fact != nil {
		return fact
	}
	text := []rune(string(s.Raw))
	return contract.Object{"source_id": s.ID, "status": s.Status, "tool": s.Tool, "preview": string(text[:min(len(text), 5200)]),
		"truncated": len(text) > 5200, "read_entry": contract.Object{"source_id": s.ID, "pointer": ""}}
}
