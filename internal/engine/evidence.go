package engine

import (
	"maps"
	"slices"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
)

type Check struct {
	Name   string `json:"check"`
	Server string `json:"server,omitempty"`
	Metric string `json:"metric,omitempty"`
	Status string `json:"status"`
}
type Assessment struct {
	Cards     []archive.EvidenceCard `json:"evidence_cards"`
	Checks    []Check                `json:"required_checks"`
	Missing   []string               `json:"missing"`
	Conflicts []string               `json:"conflicts"`
	Minute    int64                  `json:"minute,omitempty"`
}

type trace struct {
	archive.Series
	points []archive.Sample
	peak   archive.Sample
}

func assess(c intent.Card, sources []archive.Source, priorMinute int64) Assessment {
	a := Assessment{Cards: []archive.EvidenceCard{}, Checks: []Check{}, Missing: []string{}, Conflicts: []string{}}
	traces := evidenceTraces(c, sources, &a)
	servers, metrics, checks := c.Servers, c.Metrics, c.RequiredChecks
	if c.Kind == intent.Open && len(servers) == 0 {
		for _, s := range traces {
			if !slices.Contains(servers, s.Server) {
				servers = append(servers, s.Server)
			}
		}
	}
	if c.Kind == intent.Open && len(checks) == 0 {
		checks = []string{"peak", "shape", "rate_at_peak", "coverage"}
	}
	if c.Kind == intent.Open && len(metrics) == 0 {
		metrics = []string{"server_response_time"}
	}
	for _, metric := range metrics {
		ref := anchorTrace(c, metric, traces)
		minute := resolveMinute(c, ref, priorMinute)
		if minute > 0 {
			a.Minute = minute
		}
		for _, server := range servers {
			for _, check := range checks {
				evaluate(&a, c, selectTrace(traces, server, metric), ref, minute, server, metric, check, traces, sources)
			}
		}
	}
	if c.Kind == intent.Open {
		if len(servers) == 0 {
			a.Missing = append(a.Missing, "目标服务的可核实响应时延分钟曲线")
		}
		a.Missing = append(a.Missing, "监测仅覆盖已返回的路径、观测点与样本，完整总体仍待核实。", "根因需要对照同窗的日志、资源与链路证据。")
	}
	return a
}

func evidenceTraces(c intent.Card, sources []archive.Source, a *Assessment) []trace {
	var traces []trace
	conflicted := map[[2]string]bool{}
	for _, raw := range sources {
		if c.WindowAction == "refresh" && raw.Origin != nil {
			continue
		}
		for _, s := range archive.HistorySeries(raw) {
			if s.Client != c.Client || (c.Dataset != "" && s.Dataset != c.Dataset) || s.Step != 60 ||
				!s.Window.Contains(c.ResolvedWindow) || (c.WindowAction != "narrow" && s.Window != c.ResolvedWindow) {
				continue
			}
			points := s.In(c.ResolvedWindow)
			if len(points) == 0 {
				continue
			}
			current := trace{s, points, peakOf(points)}
			index := slices.IndexFunc(traces, func(t trace) bool { return t.Server == s.Server && t.Metric == s.Metric })
			if index < 0 {
				traces = append(traces, current)
				continue
			}
			old := traces[index]
			key := [2]string{s.Server, s.Metric}
			if !consistent(old, current) {
				if !conflicted[key] {
					a.Conflicts = append(a.Conflicts, s.Server+" "+s.Metric+" 的原文口径或同刻样本冲突")
				}
				conflicted[key] = true
			} else if len(points) > len(old.points) {
				traces[index] = current
			}
		}
	}
	return slices.DeleteFunc(traces, func(t trace) bool { return conflicted[[2]string{t.Server, t.Metric}] })
}

func consistent(a, b trace) bool {
	if a.SeriesScope != b.SeriesScope {
		return false
	}
	for _, p := range a.points {
		q := b.Samples[p.Time]
		if q.Value != nil {
			first, _ := contract.Float(p.Value)
			second, _ := contract.Float(q.Value)
			if first != second {
				return false
			}
		}
	}
	return true
}
func peakOf(points []archive.Sample) archive.Sample {
	peak := points[0]
	maxValue, _ := contract.Float(peak.Value)
	for _, p := range points[1:] {
		value, _ := contract.Float(p.Value)
		if value > maxValue {
			maxValue, peak = value, p
		}
	}
	return peak
}
func selectTrace(traces []trace, server, metric string) *trace {
	for i := range traces {
		if traces[i].Server == server && traces[i].Metric == metric {
			return &traces[i]
		}
	}
	return nil
}
func anchorTrace(c intent.Card, metric string, traces []trace) *trace {
	target := c.AnchorServer
	if target == "" && len(c.Servers) > 0 {
		target = c.Servers[0]
	}
	return selectTrace(traces, target, metric)
}
func resolveMinute(c intent.Card, ref *trace, prior int64) int64 {
	switch c.Anchor {
	case "peak":
		if ref != nil {
			return ref.peak.Time + int64(c.MinuteOffset)*ref.Step
		}
		return 0
	case "previous":
		if prior > 0 {
			return prior + int64(c.MinuteOffset)*60
		}
		return 0
	}
	if c.Minute > 0 {
		return c.Minute
	}
	if ref != nil && slices.Contains(c.RequiredChecks, "same_minute_direction") {
		return ref.peak.Time
	}
	return 0
}

func evaluate(a *Assessment, c intent.Card, t, ref *trace, minute int64, server, metric, name string, traces []trace, sources []archive.Source) {
	if name == "rate_at_peak" {
		checkRateAtPeak(a, c, t, server, traces)
		return
	}
	if (name == "single_direction" || name == "same_minute_direction") && c.FocusServer != "" && server != c.FocusServer {
		// A comparison still reports each path's exact value at the anchor.
		if name == "same_minute_direction" && t != nil && ref != nil && t.SeriesScope == ref.SeriesScope {
			addPoint(a, c, *t, minute, "minute")
		}
		return
	}
	ok := false
	if name == "scope_value" {
		ok = windowValues(a, c, server, metric, sources)
	} else if t != nil {
		ok = seriesCheck(a, c, *t, ref, minute, name, traces)
	}
	a.recordCheck(server, metric, name, ok)
}

func (a *Assessment) recordCheck(server, metric, name string, ok bool) {
	status := "checked"
	if !ok {
		status = "pending"
		a.Missing = append(a.Missing, server+" "+metric+" "+name+" 缺少口径一致的原文证据")
	}
	a.Checks = append(a.Checks, Check{name, server, metric, status})
}

func checkRateAtPeak(a *Assessment, c intent.Card, latency *trace, server string, traces []trace) {
	const metric = "request_rate"
	rate := selectTrace(traces, server, metric)
	aligned := latency != nil && rate != nil && sameClock(*latency, *rate)
	peakOK := aligned && addPoint(a, c, *rate, latency.peak.Time, "rate_at_peak")
	a.recordCheck(server, metric, "rate_at_peak", peakOK)
	if latency == nil || latency.peak.Time-latency.Step < c.ResolvedWindow.Start {
		return
	}
	beforeOK := aligned && addPoint(a, c, *rate, latency.peak.Time-latency.Step, "rate_before_peak")
	a.recordCheck(server, metric, "rate_before_peak", beforeOK)
}

func seriesCheck(a *Assessment, c intent.Card, t trace, ref *trace, minute int64, name string, traces []trace) bool {
	switch name {
	case "coverage":
		return len(t.points) > 0
	case "curve":
		card := makeCard(c, t, t.peak, "curve")
		card.Value, card.Unit, card.Pointer = len(t.points), "个有效样本", curvePointer(t.peak.Pointer)
		addCard(a, card)
		return len(t.points) > 0
	case "peak":
		if a.Minute == 0 && len(c.Servers) == 1 {
			a.Minute = t.peak.Time
		}
		return addPoint(a, c, t, t.peak.Time, name)
	case "peak_and_adjacent":
		peak := addPoint(a, c, t, t.peak.Time, "peak")
		before := addPoint(a, c, t, t.peak.Time-t.Step, "peak_before")
		after := addPoint(a, c, t, t.peak.Time+t.Step, "peak_after")
		if a.Minute == 0 && len(c.Servers) == 1 {
			a.Minute = t.peak.Time
		}
		return peak && before && after
	case "minute":
		if c.Anchor == "peak" && (ref == nil || t.SeriesScope != ref.SeriesScope) {
			return false
		}
		return addPoint(a, c, t, minute, "minute")
	case "single_direction", "same_minute_direction":
		if name == "same_minute_direction" && (ref == nil || ref.SeriesScope != t.SeriesScope) {
			return false
		}
		before := addPoint(a, c, t, minute-t.Step, "previous_minute")
		now := addPoint(a, c, t, minute, "minute")
		if !before || !now {
			return false
		}
		start, _ := contract.Float(t.Samples[minute-t.Step].Value)
		end, _ := contract.Float(t.Samples[minute].Value)
		direction := "持平"
		if end > start {
			direction = "上升"
		} else if end < start {
			direction = "下降"
		}
		addDerived(a, c, t, "direction", minute, direction, t.Samples[minute-t.Step], t.Samples[minute])
		return true
	case "shape":
		return addShape(a, c, t, traces)
	case "synchrony":
		if ref == nil || ref.SeriesScope != t.SeriesScope {
			return false
		}
		return addPoint(a, c, t, minute, "minute")
	default:
		return false
	}
}

func sameClock(a, b trace) bool {
	x, y := a.SeriesScope, b.SeriesScope
	x.Metric, x.Unit, x.Expression = y.Metric, y.Unit, y.Expression
	return x == y
}
func addPoint(a *Assessment, c intent.Card, t trace, at int64, kind string) bool {
	p := t.Samples[at]
	if p.Value == nil || at < c.ResolvedWindow.Start || at > c.ResolvedWindow.End {
		return false
	}
	card := makeCard(c, t, p, kind)
	card.Pointer += "/1"
	addCard(a, card)
	return true
}
func makeCard(c intent.Card, t trace, p archive.Sample, kind string) archive.EvidenceCard {
	at := time.Unix(p.Time, 0).UTC().Add(time.Duration(t.OffsetMinutes) * time.Minute)
	coverage := maps.Clone(t.Coverage)
	if coverage == nil {
		coverage = contract.Object{}
	}
	coverage["finite_samples"], coverage["sampling_seconds"] = len(t.points), t.Step
	coverage["source_window"] = t.Window
	coverage["observation_point"] = "unconfirmed"
	return archive.EvidenceCard{Kind: kind, Path: t.Path, Metric: t.Metric, Value: p.Value, Unit: t.Unit, Timestamp: p.Time,
		TimeLabel: at.Format("15:04"), Window: c.ResolvedWindow, Coverage: coverage, SourceID: t.SourceID, Pointer: p.Pointer}
}
func addDerived(a *Assessment, c intent.Card, t trace, kind string, at int64, value any, points ...archive.Sample) {
	card := makeCard(c, t, t.Samples[at], kind)
	card.Value, card.Unit = value, ""
	for _, p := range points {
		card.References = append(card.References, archive.SampleRef{SourceID: t.SourceID, Pointer: p.Pointer + "/1"})
	}
	addCard(a, card)
}
func addCard(a *Assessment, card archive.EvidenceCard) {
	for _, p := range a.Cards {
		if p.Kind == card.Kind && p.Path == card.Path && p.Metric == card.Metric && p.Timestamp == card.Timestamp && p.Pointer == card.Pointer && p.SourceID == card.SourceID {
			return
		}
	}
	a.Cards = append(a.Cards, card)
}
func windowValues(a *Assessment, c intent.Card, server, metric string, sources []archive.Source) bool {
	var found []archive.EvidenceCard
	for _, source := range sources {
		if c.WindowAction == "refresh" && source.Origin != nil {
			continue
		}
		for _, card := range archive.WindowMetrics(source, c.ResolvedWindow, archive.Path{Client: c.Client, Server: server}) {
			if card.Metric == metric && card.Kind == "window_"+c.Statistic {
				found = append(found, card)
			}
		}
	}
	if len(found) == 0 {
		return false
	}
	for _, card := range found {
		addCard(a, card)
	}
	return true
}
