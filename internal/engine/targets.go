package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

// TargetSpec defines a single verifiable objective inside a Worker task,
// kept separate from the authorized server/tool permission boundary.
type TargetSpec struct {
	ID           string          `json:"target_id"`
	Question     string          `json:"question,omitempty"`
	Client       string          `json:"client,omitempty"`
	Server       string          `json:"server,omitempty"`
	Discovery    string          `json:"discovery,omitempty"`
	Metrics      []string        `json:"metrics,omitempty"`
	Granularity  string          `json:"granularity,omitempty"`
	Window       contract.Window `json:"window,omitempty"`
	AnchorServer string          `json:"anchor_server,omitempty"`
	Required     bool            `json:"required"`
	Purpose      string          `json:"purpose,omitempty"`
	Unauthorized bool            `json:"unauthorized,omitempty"`
	RejectReason string          `json:"reject_reason,omitempty"`
}

// TargetResult reports verified coverage for one TargetSpec after settlement.
type TargetResult struct {
	TargetID   string              `json:"target_id"`
	Server     string              `json:"server,omitempty"`
	Metrics    []string            `json:"metrics,omitempty"`
	Status     string              `json:"status"` // covered | partial | missing | conflict | not_authorized
	Required   bool                `json:"required"`
	References []archive.SampleRef `json:"references,omitempty"`
	Reason     string              `json:"reason,omitempty"`
}

// WorkerEvidence links one finding to an authorized source and JSON Pointer.
type WorkerEvidence struct {
	TargetID string `json:"target_id,omitempty"`
	SourceID string `json:"source_id"`
	Pointer  string `json:"pointer"`
	Note     string `json:"note,omitempty"`
}

// WorkerSubmission is the structured handoff for return_mode=answer.
type WorkerSubmission struct {
	Findings   []string         `json:"findings"`
	Evidence   []WorkerEvidence `json:"evidence"`
	Missing    []string         `json:"missing,omitempty"`
	NextAction string           `json:"next_action,omitempty"`
	Escalate   bool             `json:"escalate,omitempty"`
}

func parseTargets(raw any, spec TaskSpec, input contract.Input, card intent.Card) ([]TargetSpec, error) {
	items := contract.List(raw)
	if len(items) == 0 {
		return synthesizeTargets(spec, card), nil
	}
	out := make([]TargetSpec, 0, len(items))
	for i, item := range items {
		row := contract.Map(item)
		if row == nil {
			return nil, fmt.Errorf("targets[%d] 必须是对象", i)
		}
		target := TargetSpec{
			ID:           fmt.Sprintf("%s_t%d", spec.ID, i+1),
			Question:     strings.TrimSpace(contract.String(row["question"])),
			Client:       strings.TrimSpace(contract.String(row["client"])),
			Server:       strings.TrimSpace(contract.String(row["server"])),
			Discovery:    strings.TrimSpace(contract.String(row["discovery"])),
			Metrics:      contract.Strings(row["metrics"]),
			Granularity:  strings.TrimSpace(contract.String(row["granularity"])),
			AnchorServer: strings.TrimSpace(contract.String(row["anchor_server"])),
			Purpose:      strings.TrimSpace(contract.String(row["purpose"])),
			Window:       spec.Window,
		}
		if target.Client == "" {
			target.Client = spec.Client
		}
		if target.Granularity == "" {
			target.Granularity = card.Granularity
			if target.Granularity == "" && slices.Contains(spec.Tools, "insights_metric_history") {
				target.Granularity = "minute"
			}
		}
		if len(target.Metrics) == 0 && len(card.Metrics) > 0 {
			target.Metrics = slices.Clone(card.Metrics)
		}
		if w := contract.Map(row["window"]); w != nil {
			parsed, err := contract.ParseWindow(w["start"], w["end"])
			if err != nil || !spec.Window.Contains(parsed) {
				return nil, fmt.Errorf("targets[%d].window 超出任务时间窗", i)
			}
			target.Window = parsed
		}
		if req, ok := row["required"].(bool); ok {
			target.Required = req
		} else {
			target.Required = true
		}
		// User-requested targets cannot be downgraded to optional.
		if isUserRequestedTarget(target, input, card) {
			target.Required = true
		}
		if spec.Family == mcp.Business && target.Server != "" && !slices.Contains(spec.Servers, target.Server) {
			target.Unauthorized = true
			target.RejectReason = "未确认服务范围，尚未出站"
		}
		if target.Client != "" && spec.Client != "" && target.Client != spec.Client {
			target.Unauthorized = true
			target.RejectReason = "目标客户端超出任务范围"
		}
		out = append(out, target)
	}
	return out, nil
}

func synthesizeTargets(spec TaskSpec, card intent.Card) []TargetSpec {
	metrics := slices.Clone(card.Metrics)
	granularity := card.Granularity
	if slices.Contains(spec.Tools, "insights_metric_history") {
		granularity = "minute"
	} else if slices.Contains(spec.Tools, "insights_query_metrics") && granularity == "" {
		granularity = "window"
	}
	if len(spec.Servers) > 0 && (slices.Contains(spec.Tools, "insights_metric_history") || len(spec.Tools) == 0) {
		out := make([]TargetSpec, 0, len(spec.Servers))
		for i, server := range spec.Servers {
			out = append(out, TargetSpec{
				ID:          fmt.Sprintf("%s_t%d", spec.ID, i+1),
				Question:    spec.Question,
				Client:      spec.Client,
				Server:      server,
				Metrics:     slices.Clone(metrics),
				Granularity: granularity,
				Window:      spec.Window,
				Required:    true,
			})
		}
		return out
	}
	return []TargetSpec{{
		ID:          spec.ID + "_t1",
		Question:    spec.Question,
		Client:      spec.Client,
		Metrics:     metrics,
		Granularity: granularity,
		Window:      spec.Window,
		Required:    true,
	}}
}

func isUserRequestedTarget(t TargetSpec, input contract.Input, card intent.Card) bool {
	if t.Server != "" && (slices.Contains(card.Servers, t.Server) || intent.KnownName(input.Question(), t.Server, contract.String(input["server"]))) {
		return true
	}
	for _, m := range t.Metrics {
		if slices.Contains(card.Metrics, m) && len(card.Servers) > 0 {
			return true
		}
	}
	return false
}

func sourceMatchesTask(source archive.Source, spec TaskSpec) bool {
	if source.Status != "ok" {
		return false
	}
	if spec.Family == mcp.Native {
		return source.Family == string(mcp.Native)
	}
	if source.Family != string(mcp.Business) {
		return false
	}
	switch source.Tool {
	case "insights_metric_history":
		series := archive.HistorySeries(source)
		for _, s := range series {
			if spec.Client != "" && s.Client != spec.Client {
				continue
			}
			if spec.Dataset != "" && s.Dataset != spec.Dataset {
				continue
			}
			if spec.Window.Valid() && !s.Window.Contains(spec.Window) {
				continue
			}
			if len(spec.Servers) > 0 && !slices.Contains(spec.Servers, s.Server) {
				continue
			}
			return true
		}
		return false
	case "insights_query_metrics":
		w := recoveryWindow(source.Arguments)
		if spec.Window.Valid() && w.Valid() && w != spec.Window {
			return false
		}
		if len(spec.Servers) == 0 {
			return true
		}
		for _, card := range archive.WindowMetrics(source, w, archive.Path{Client: spec.Client}) {
			if slices.Contains(spec.Servers, card.Server) {
				return true
			}
		}
		return false
	case "insights_list_paths":
		return len(archive.ObservedPaths(source, spec.Window)) > 0
	default:
		return true
	}
}

func buildSharedBrief(spec TaskSpec, all []archive.Source, card intent.Card, result Assessment) contract.Object {
	if len(spec.SourceIDs) == 0 {
		return nil
	}
	byID := map[string]archive.Source{}
	for _, s := range all {
		byID[s.ID] = s
	}
	var facts []contract.Object
	var confirmedServers []string
	var hypotheses []string
	for _, id := range spec.SourceIDs {
		src, ok := byID[id]
		if !ok || !sourceMatchesTask(src, spec) {
			continue
		}
		for _, s := range archive.HistorySeries(src) {
			if len(spec.Servers) > 0 && !slices.Contains(spec.Servers, s.Server) {
				continue
			}
			if s.Server != "" && !slices.Contains(confirmedServers, s.Server) {
				confirmedServers = append(confirmedServers, s.Server)
			}
			pts := s.In(spec.Window)
			item := contract.Object{
				"source_id": src.ID, "client": s.Client, "server": s.Server, "metric": s.Metric, "unit": s.Unit,
				"pointer": s.Pointer, "samples": len(pts), "window": s.Window,
			}
			if len(pts) > 0 {
				peak := peakOf(pts)
				item["peak"] = contract.Object{"timestamp": peak.Time, "value": peak.Value, "pointer": peak.Pointer + "/1"}
			}
			facts = append(facts, item)
		}
		for _, p := range archive.ObservedPaths(src, spec.Window) {
			if spec.Client != "" && p.Client != spec.Client {
				continue
			}
			if len(spec.Servers) > 0 && !slices.Contains(spec.Servers, p.Server) {
				continue
			}
			if p.Server != "" && !slices.Contains(confirmedServers, p.Server) {
				confirmedServers = append(confirmedServers, p.Server)
			}
		}
		if src.Tool == "insights_find_anomalies" {
			hypotheses = append(hypotheses, "异常排名属于初步线索，尚需对应路径的分钟或资源证据核实。")
		}
	}
	for _, c := range result.Cards {
		if !slices.Contains(spec.SourceIDs, c.SourceID) {
			continue
		}
		if len(spec.Servers) > 0 && c.Server != "" && !slices.Contains(spec.Servers, c.Server) {
			continue
		}
		facts = append(facts, contract.Object{
			"kind": c.Kind, "client": c.Client, "server": c.Server, "metric": c.Metric,
			"value": c.Value, "unit": c.Unit, "timestamp": c.Timestamp, "time_label": c.TimeLabel,
			"source_id": c.SourceID, "pointer": c.Pointer,
		})
	}
	slices.Sort(confirmedServers)
	brief := contract.Object{
		"window":            spec.Window,
		"client":            spec.Client,
		"confirmed_servers": confirmedServers,
		"source_ids":        spec.SourceIDs,
		"verified_facts":    facts,
		"missing":           result.Missing,
	}
	if result.Minute > 0 {
		brief["aligned_minute"] = result.Minute
	}
	if len(hypotheses) > 0 {
		brief["hypotheses"] = hypotheses
	}
	if len(result.Conflicts) > 0 {
		brief["conflicts"] = result.Conflicts
	}
	return brief
}

func evaluateFirstResult(spec TaskSpec, fetched []archive.Source) ([]TargetResult, []string, string) {
	return evaluateTargetsAgainstSources(spec, fetched, nil)
}

func evaluateTargetsAgainstSources(spec TaskSpec, sources []archive.Source, cited []WorkerEvidence) ([]TargetResult, []string, string) {
	if len(spec.Targets) == 0 {
		return nil, nil, "failed"
	}
	results := make([]TargetResult, 0, len(spec.Targets))
	var missing []string
	coveredCount, requiredTotal, requiredCovered, unauthorizedCount := 0, 0, 0, 0
	for _, target := range spec.Targets {
		if target.Required {
			requiredTotal++
		}
		if target.Unauthorized {
			unauthorizedCount++
			reason := target.RejectReason
			if reason == "" {
				reason = "未确认服务范围，尚未出站"
			}
			results = append(results, TargetResult{
				TargetID: target.ID, Server: target.Server, Metrics: target.Metrics,
				Status: "not_authorized", Required: target.Required, Reason: reason,
			})
			missing = append(missing, formatTargetGap(target, reason))
			continue
		}
		refs, status, reason := matchTargetEvidence(target, spec, sources, cited)
		results = append(results, TargetResult{
			TargetID: target.ID, Server: target.Server, Metrics: target.Metrics,
			Status: status, Required: target.Required, References: refs, Reason: reason,
		})
		if status == "covered" {
			coveredCount++
			if target.Required {
				requiredCovered++
			}
		} else {
			missing = append(missing, formatTargetGap(target, reason))
		}
	}
	assessment := "failed"
	switch {
	case coveredCount == len(spec.Targets) && unauthorizedCount == 0:
		assessment = "complete"
	case coveredCount > 0 && requiredTotal > 0 && requiredCovered == requiredTotal && unauthorizedCount == 0:
		assessment = "complete"
	case coveredCount > 0:
		assessment = "partial"
	case unauthorizedCount > 0:
		assessment = "escalate"
	}
	return results, missing, assessment
}

func formatTargetGap(t TargetSpec, reason string) string {
	label := t.Server
	if label == "" {
		label = t.Question
	}
	if label == "" {
		label = t.ID
	}
	if reason == "" {
		reason = "缺少符合口径的原文证据"
	}
	return label + ": " + reason
}

func matchTargetEvidence(target TargetSpec, spec TaskSpec, sources []archive.Source, cited []WorkerEvidence) ([]archive.SampleRef, string, string) {
	var refs []archive.SampleRef
	if target.Granularity == "minute" || slices.Contains(spec.Tools, "insights_metric_history") {
		neededMetrics := target.Metrics
		if len(neededMetrics) == 0 {
			neededMetrics = []string{"server_response_time"}
		}
		question := target.Question + " " + spec.Question
		needsPair := target.AnchorServer != "" || strings.Contains(question, "前一分钟") || strings.Contains(question, "两个时刻")
		peakPair := needsPair && (target.AnchorServer != "" || strings.Contains(question, "峰") || strings.Contains(question, "最高"))
		foundMetrics := map[string]bool{}
		partialReason := ""
		for _, src := range sources {
			if src.Status != "ok" {
				continue
			}
			for _, s := range archive.HistorySeries(src) {
				if target.Client != "" && s.Client != target.Client {
					continue
				}
				if target.Server != "" && s.Server != target.Server {
					continue
				}
				if target.Window.Valid() && !s.Window.Contains(target.Window) {
					continue
				}
				if len(neededMetrics) > 0 && !slices.Contains(neededMetrics, s.Metric) {
					continue
				}
				pts := s.In(target.Window)
				if len(pts) == 0 {
					continue
				}
				if len(cited) > 0 && !hasCitationForSeries(cited, src.ID, s.Pointer) {
					continue
				}
				if needsPair && len(pts) < 2 {
					partialReason = s.Metric + " 只有一个采样点，缺少可比相邻样本"
					refs = append(refs, archive.SampleRef{SourceID: src.ID, Pointer: s.Pointer})
					continue
				}
				if peakPair {
					pair, ok := peakMinuteRefs(target, s, sources, cited)
					if !ok {
						partialReason = s.Metric + " 缺少峰值时刻和前一分钟的对应采样或引用"
						continue
					}
					refs = append(refs, pair...)
					foundMetrics[s.Metric] = true
					continue
				}
				if needsPair && len(cited) > 0 && !hasPairCitationForSeries(cited, src.ID, s.Pointer) {
					partialReason = s.Metric + " 仅引用了单个时刻，缺少对比时刻"
					refs = append(refs, archive.SampleRef{SourceID: src.ID, Pointer: s.Pointer})
					continue
				}
				foundMetrics[s.Metric] = true
				refs = append(refs, archive.SampleRef{SourceID: src.ID, Pointer: s.Pointer})
			}
		}
		if len(foundMetrics) == len(neededMetrics) {
			return refs, "covered", ""
		}
		var lack []string
		for _, m := range neededMetrics {
			if !foundMetrics[m] {
				lack = append(lack, m)
			}
		}
		if partialReason != "" {
			return refs, "partial", partialReason
		}
		if len(foundMetrics) > 0 {
			return refs, "partial", "缺少指标 " + strings.Join(lack, ", ")
		}
		return nil, "missing", "缺少指标 " + strings.Join(lack, ", ")
	}

	// Non-minute targets: match citations if supplied, or ok sources in scope.
	if len(cited) > 0 {
		for _, c := range cited {
			if c.TargetID == "" || c.TargetID == target.ID {
				refs = append(refs, archive.SampleRef{SourceID: c.SourceID, Pointer: c.Pointer})
			}
		}
		if len(refs) > 0 {
			return refs, "covered", ""
		}
		return nil, "missing", "未提供可核验的来源指针"
	}
	for _, src := range sources {
		if src.Status == "ok" {
			refs = append(refs, archive.SampleRef{SourceID: src.ID, Pointer: ""})
		}
	}
	if len(refs) > 0 {
		return refs, "covered", ""
	}
	return nil, "missing", "未取得有效工具回执"
}

func hasCitationForSeries(cited []WorkerEvidence, sourceID, seriesPointer string) bool {
	for _, c := range cited {
		if c.SourceID == sourceID && (c.Pointer == seriesPointer || strings.HasPrefix(c.Pointer, seriesPointer+"/")) {
			return true
		}
	}
	return false
}

// Resolve the anchor from latency, never from the metric being compared.
func peakMinuteRefs(t TargetSpec, series archive.Series, sources []archive.Source, cited []WorkerEvidence) ([]archive.SampleRef, bool) {
	anchor := t.AnchorServer
	if anchor == "" {
		anchor = series.Server
	}
	var peak int64
	var best float64
	for _, src := range sources {
		if src.Status != "ok" {
			continue
		}
		for _, s := range archive.HistorySeries(src) {
			if s.Server != anchor || s.Client != series.Client || s.Metric != "server_response_time" || s.Dataset != series.Dataset || !s.Window.Contains(t.Window) {
				continue
			}
			for _, p := range s.In(t.Window) {
				if v, ok := contract.Float(p.Value); ok && (peak == 0 || v > best || v == best && p.Time < peak) {
					best, peak = v, p.Time
				}
			}
		}
	}
	if peak == 0 || peak-60 < t.Window.Start {
		return nil, false
	}
	var refs []archive.SampleRef
	for _, ts := range []int64{peak - 60, peak} {
		p := series.Samples[ts]
		if p.Pointer == "" {
			return nil, false
		}
		if len(cited) > 0 && !slices.ContainsFunc(cited, func(e WorkerEvidence) bool {
			return (e.TargetID == "" || e.TargetID == t.ID) && e.SourceID == series.SourceID && (e.Pointer == p.Pointer || e.Pointer == p.Pointer+"/1")
		}) {
			return nil, false
		}
		refs = append(refs, archive.SampleRef{SourceID: series.SourceID, Pointer: p.Pointer})
	}
	return refs, true
}

func hasPairCitationForSeries(cited []WorkerEvidence, sourceID, seriesPointer string) bool {
	pts := map[string]bool{}
	for _, c := range cited {
		if c.SourceID != sourceID {
			continue
		}
		if c.Pointer == seriesPointer {
			return true
		}
		if rest, ok := strings.CutPrefix(c.Pointer, seriesPointer+"/"); ok && rest != "" {
			idx, _, _ := strings.Cut(rest, "/")
			pts[idx] = true
		}
	}
	return len(pts) >= 2
}

func verifySubmission(sub WorkerSubmission, visible func(string) (archive.Source, bool)) ([]WorkerEvidence, []string) {
	var verified []WorkerEvidence
	var errorsList []string
	for _, ev := range sub.Evidence {
		if !archive.ValidSourceID(ev.SourceID) {
			errorsList = append(errorsList, "无效的 source_id: "+ev.SourceID)
			continue
		}
		src, ok := visible(ev.SourceID)
		if !ok || src.Status != "ok" {
			errorsList = append(errorsList, "source_id 不在当前任务授权范围内或状态无效: "+ev.SourceID)
			continue
		}
		if ev.Pointer == "" {
			errorsList = append(errorsList, "证据缺少可读原文 pointer: "+ev.SourceID)
			continue
		}
		if _, err := archive.Pointer(src.Raw, ev.Pointer); err != nil {
			errorsList = append(errorsList, fmt.Sprintf("原文 pointer 不可解析 (%s %s): %v", ev.SourceID, ev.Pointer, err))
			continue
		}
		verified = append(verified, ev)
	}
	return verified, errorsList
}

func canFetchMissingLocally(spec TaskSpec, results []TargetResult) bool {
	if spec.LocalOnly || len(spec.Tools) == 0 {
		return false
	}
	for _, tr := range results {
		if tr.Status == "not_authorized" {
			return false
		}
	}
	return true
}

func allTargetsUnauthorized(targets []TargetSpec) bool {
	if len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if !t.Unauthorized {
			return false
		}
	}
	return true
}

// A fetch and an anchored comparison may concern the same metric but prove different things.
func coverageKey(task TaskSpec, result TargetResult) string {
	metrics := slices.Clone(result.Metrics)
	slices.Sort(metrics)
	for _, target := range task.Targets {
		if target.ID != result.TargetID {
			continue
		}
		key, _ := contract.JSON([]any{task.Family, task.Dataset, target.Client, result.Server, metrics, target.Window, target.Granularity, target.AnchorServer, target.Question, task.Mode})
		return string(key)
	}
	return task.ID + "|" + result.TargetID
}

func targetCoverageGaps(tasks []TaskResult) ([]string, bool) {
	var gaps []string
	requiredMissing := false
	covered := map[string]bool{}
	for _, t := range tasks {
		for _, tr := range t.TargetResults {
			key := coverageKey(t.Spec, tr)
			if tr.Status == "covered" && tr.Server != "" {
				covered[key] = true
			}
		}
	}
	for _, t := range tasks {
		for _, tr := range t.TargetResults {
			if tr.Status == "covered" {
				continue
			}
			key := coverageKey(t.Spec, tr)
			if tr.Server != "" && covered[key] {
				continue
			}
			if tr.Required {
				requiredMissing = true
			}
			msg := tr.Server
			if msg == "" {
				msg = tr.TargetID
			}
			if tr.Reason != "" {
				msg += " (" + tr.Reason + ")"
			}
			if !slices.Contains(gaps, msg) {
				gaps = append(gaps, msg)
			}
		}
	}
	return gaps, requiredMissing
}
