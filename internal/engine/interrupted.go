package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func (r *investigation) storeAndCommitSource(ctx context.Context, role string, meta archive.Meta, raw json.RawMessage) (archive.Source, error) {
	if r.service == nil || r.service.Memory == nil {
		source, err := r.archive.Store(meta, raw)
		if err != nil {
			return source, err
		}
		return source, nil
	}
	meta.StorageVersion = memory.SourceStorageVersion
	prepared, err := r.archive.Prepare(meta, raw)
	if err != nil {
		return archive.Source{}, err
	}
	facts := archive.ExtractFacts(prepared)
	frame, frameErr := r.receiptFrame(prepared)
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = r.service.Memory.CommitSource(commitCtx, r.admission.Turn, memory.SourceRecord{
		Meta: prepared.Meta, Raw: prepared.Raw, Facts: facts, Receipt: frame, Root: r.archive.Root,
	})
	if err != nil {
		return archive.Source{}, err
	}
	published := r.archive.Publish(prepared)
	if frameErr != nil {
		r.emit("source_recovery_commit_failed", role, contract.Object{"source_id": published.ID, "tool": published.Tool, "query_id": published.QueryID, "error": frameErr.Error()})
	} else if frame != nil {
		r.emit("source_recovery_committed", role, contract.Object{"source_id": published.ID, "tool": published.Tool, "query_id": published.QueryID})
	}
	if path, expErr := r.archive.ExportOriginal(published); expErr != nil {
		r.emit("source_export_failed", role, contract.Object{"source_id": published.ID, "error": expErr.Error()})
	} else {
		published = r.archive.SetExportPath(published.ID, path)
	}
	return published, nil
}

func (r *investigation) receiptFrame(source archive.Source) (*memory.ReceiptFrame, error) {
	w := recoveryWindow(source.Arguments)
	confirmed := intent.Card{Client: r.card.Client, Dataset: r.card.Dataset, Granularity: "window", Kind: intent.Open}
	if source.QueryID == "" || !r.scope.Window.Contains(w) || !r.receiptRoute(source.Meta) ||
		!matchesReceipt(source, confirmed, w) {
		return nil, nil
	}
	card, err := r.archive.Redact.JSON(r.card)
	if err != nil {
		return nil, err
	}
	frame := memory.ReceiptFrame{Scope: r.scope, Intent: json.RawMessage(card)}
	body, err := r.archive.Redact.JSON(frame)
	if err != nil {
		return nil, err
	}
	if err = contract.Decode(body, &frame); err != nil {
		return nil, err
	}
	return &frame, nil
}

func (r *investigation) interruptedReceipts() []memory.InterruptedReceipt {
	items, err := r.service.Memory.InterruptedReceipts(r.evidence, r.admission.Turn)
	if err != nil {
		r.emit("interrupted_receipts_read_failed", "system", contract.Object{"error": err.Error()})
	}
	return items
}

func (r *investigation) resolveContinuation(receipts []memory.InterruptedReceipt) {
	if !bareContinuation(r.input.Question()) {
		return
	}
	lastDelivered := 0
	if turns := r.admission.History; len(turns) != 0 {
		lastDelivered = turns[len(turns)-1].Seq
	}
	for _, item := range receipts {
		if item.Turn.Seq <= lastDelivered {
			return
		}
		prior := item.Frame.Scope
		if !r.continuationScope(prior) || !r.receiptRoute(item.Meta) {
			continue
		}
		var card intent.Card
		if err := contract.Decode(item.Frame.Intent, &card); err != nil || card.ResolvedWindow != prior.Window ||
			card.MissingClarification != "" || !continuationSubject(r.input, card) {
			continue
		}
		source, err := item.Original()
		if err != nil {
			r.skipReceipt(item, originalFailure(err), err)
			continue
		}
		w := recoveryWindow(source.Arguments)
		if !prior.Window.Contains(w) || !matchesReceipt(source, card, w) {
			continue
		}
		r.prior.Scope, r.prior.Interrupted, r.prior.Minute = prior, &card, 0
		r.emit("interrupted_scope_available", "system", contract.Object{"origin_run_id": item.Turn.RunID, "scope": prior})
		return
	}
}

func bareContinuation(question string) bool {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(question), "。.!！?？")) {
	case "继续", "继续查", "继续调查", "继续补查", "接着查", "continue", "resume":
		return true
	default:
		return false
	}
}

func (r *investigation) continuationScope(scope memory.Scope) bool {
	for _, value := range []struct{ key, known string }{
		{"target_cluster", scope.Cluster}, {"target_namespace", scope.Namespace}, {"target_resource", scope.Resource},
	} {
		if current, supplied := r.input[value.key].(string); supplied && strings.TrimSpace(current) != value.known {
			return false
		}
	}
	w, err := r.input.Window()
	return err == nil && (!w.Valid() || w == scope.Window) && scope.Window.Valid() &&
		(scope.Namespace == "" || slices.Contains(r.service.Config.Namespaces, "*") || slices.Contains(r.service.Config.Namespaces, scope.Namespace))
}

func continuationSubject(in contract.Input, card intent.Card) bool {
	client, server := contract.String(in["client"]), contract.String(in["server"])
	return card.Client != "" && (client == "" || card.Client == client) &&
		(server == "" || (len(card.Servers) == 1 && card.Servers[0] == server)) && in["metric_query"] == nil
}

func (r *investigation) mountInterrupted(receipts []memory.InterruptedReceipt) {
	if len(receipts) == 0 {
		return
	}
	r.recovered = make(map[recoveryQuery]archive.Source)
	for _, item := range receipts {
		source, ok := r.mountReceipt(item)
		if !ok {
			continue
		}
		key, ok := queryFromReceipt(source.Family, source.Tool, source.Arguments)
		if !ok {
			continue
		}
		if previous, found := r.recovered[key]; !found {
			r.recovered[key] = source
		} else if previous.Hash != source.Hash {
			// Multiple different originals need a fresh query. The evidence
			// assessment can still flag conflicting verified samples.
			r.recovered[key] = archive.Source{}
		}
	}
}

func (r *investigation) mountReceipt(item memory.InterruptedReceipt) (archive.Source, bool) {
	if item.Invalid != nil {
		r.skipReceipt(item, "invalid_record", item.Invalid)
		return archive.Source{}, false
	}
	if !r.receiptRoute(item.Meta) {
		r.skipReceipt(item, "route_mismatch", nil)
		return archive.Source{}, false
	}
	prior, current := item.Frame.Scope, r.scope
	queryWindow := recoveryWindow(item.Meta.Arguments)
	if prior.Cluster != current.Cluster || prior.Namespace != current.Namespace || prior.Resource != current.Resource ||
		!prior.Window.Contains(queryWindow) || !r.windowFitsReceipt(queryWindow, item.Meta.Tool) {
		r.skipReceipt(item, "scope_mismatch", nil)
		return archive.Source{}, false
	}
	source, err := item.Original()
	if err != nil {
		r.skipReceipt(item, originalFailure(err), err)
		return archive.Source{}, false
	}
	if !r.matchesCurrentReceipt(source) {
		r.skipReceipt(item, "task_scope_or_coverage_mismatch", nil)
		return archive.Source{}, false
	}
	if err = r.archive.Mount(source.Meta, source.Raw); err != nil {
		r.skipReceipt(item, "mount_failed", err)
		return archive.Source{}, false
	}
	r.emit("interrupted_source_restored", "system", contract.Object{"source_id": source.ID, "origin_run_id": item.Turn.RunID})
	return source, true
}

func (r *investigation) matchesCurrentReceipt(source archive.Source) bool {
	card := r.card
	if client := contract.String(r.input["client"]); client != "" && client != card.Client {
		return false
	}
	if server := contract.String(r.input["server"]); server != "" {
		if !selected(card.Servers, server) {
			return false
		}
		card.Servers = []string{server}
	}
	return matchesReceipt(source, card, r.scope.Window)
}

func (r *investigation) windowFitsReceipt(w contract.Window, tool string) bool {
	return w == r.scope.Window ||
		(tool == "insights_metric_history" && r.card.WindowAction == "narrow" && w.Contains(r.scope.Window))
}

func (r *investigation) skipReceipt(item memory.InterruptedReceipt, reason string, err error) {
	details := contract.Object{"source_id": item.SourceID, "origin_run_id": item.Turn.RunID, "reason": reason}
	if err != nil {
		details["error"] = err.Error()
	}
	r.emit("interrupted_source_skipped", "system", details)
}

func originalFailure(err error) string {
	switch {
	case errors.Is(err, memory.ErrOriginalHash):
		return "hash_mismatch"
	case errors.Is(err, os.ErrNotExist):
		return "original_missing"
	default:
		return "original_unavailable"
	}
}

func (r *investigation) receiptRoute(meta archive.Meta) bool {
	profile := r.service.Config.Profile
	return (profile == meta.Family || profile == "integrated") && memory.RouteMatches(meta, r.service.Config)
}

func recoveryWindow(args contract.Object) contract.Window {
	bounds := contract.Map(args["time"])
	window, _ := contract.ParseWindow(bounds["start"], bounds["end"])
	return window
}

// A recovery candidate must contain material the program can verify for the
// current path. The original response, not the saved intent, proves coverage.
func matchesReceipt(source archive.Source, card intent.Card, window contract.Window) bool {
	if source.Family != string(mcp.Business) || source.Status != "ok" || card.Client == "" {
		return false
	}
	if source.Tool == "insights_metric_history" {
		if card.Granularity != "minute" && card.Kind != intent.Open {
			return false
		}
		for _, curve := range archive.HistorySeries(source) {
			if curve.Step == 60 && curve.Client == card.Client &&
				(card.Dataset == "" || curve.Dataset == card.Dataset) && selected(card.Servers, curve.Server) &&
				selected(card.Metrics, curve.Metric) && len(curve.In(window)) > 0 {
				return true
			}
		}
		return false
	}
	if source.Tool != "insights_query_metrics" || card.Granularity != "window" {
		return false
	}
	for _, raw := range contract.List(source.Arguments["plans"]) {
		plan := contract.Map(raw)
		path, ok := archive.Endpoints(plan["filters"])
		if !ok || path.Client != card.Client || !selected(card.Servers, path.Server) ||
			(card.Dataset != "" && plan["datasetId"] != card.Dataset) {
			return false
		}
	}
	return slices.ContainsFunc(archive.WindowMetrics(source, window, archive.Path{Client: card.Client}), func(value archive.EvidenceCard) bool {
		return selected(card.Servers, value.Server) && selected(card.Metrics, value.Metric)
	})
}

func selected(items []string, value string) bool {
	return len(items) == 0 || slices.Contains(items, value)
}

type recoveryQuery struct{ family, tool, arguments string }

func queryFromReceipt(family, tool string, args contract.Object) (recoveryQuery, bool) {
	w := recoveryWindow(args)
	if !w.Valid() {
		return recoveryQuery{}, false
	}
	normalized := maps.Clone(args)
	bounds := maps.Clone(contract.Map(args["time"]))
	bounds["start"], bounds["end"] = w.Start, w.End
	normalized["time"] = bounds
	raw, err := contract.JSON(normalized)
	return recoveryQuery{family, tool, string(raw)}, err == nil
}

func (r *investigation) recoveredResult(family mcp.Family, tool string, args contract.Object) archive.Source {
	if len(r.recovered) == 0 {
		return archive.Source{}
	}
	key, ok := queryFromReceipt(string(family), tool, args)
	if !ok {
		return archive.Source{}
	}
	source := r.recovered[key]
	if source.ID == "" || receiptHasPendingCheck(r.result, tool, args) {
		return archive.Source{}
	}
	old, _ := contract.JSON(source.Context["server_identity"])
	current, _ := contract.JSON(r.mcp.Identity(family))
	if string(old) != string(current) {
		return archive.Source{}
	}
	return source
}

// A response can be successful yet lack a sample required by the current
// investigation. In that case a new authorized read may fill the gap.
func receiptHasPendingCheck(progress Assessment, tool string, args contract.Object) bool {
	if len(progress.Conflicts) > 0 {
		return true
	}
	for _, check := range progress.Checks {
		if check.Status != "pending" {
			continue
		}
		switch tool {
		case "insights_metric_history":
			if contract.String(args["server"]) != check.Server || !slices.Contains(contract.Strings(args["metrics"]), check.Metric) {
				continue
			}
			switch check.Name {
			case "shape":
				continue // This can need a second, comparative path.
			case "minute", "same_minute_direction", "synchrony", "single_direction":
				if progress.Minute == 0 {
					continue // The time anchor may still need another path.
				}
			}
			return true
		case "insights_query_metrics":
			for _, raw := range contract.List(args["plans"]) {
				plan := contract.Map(raw)
				path, ok := archive.Endpoints(plan["filters"])
				if ok && (path.Server == "" || path.Server == check.Server) && slices.Contains(contract.Strings(plan["metrics"]), check.Metric) {
					return true
				}
			}
		}
	}
	return false
}
