package replay

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type scorer struct {
	store *memory.Store
	owner string
}

func score(dir string, f fixture, runs []engine.Delivery) []Item {
	return scorer{}.score(dir, f, runs)
}

func (sc scorer) score(dir string, f fixture, runs []engine.Delivery) []Item {
	var checks []Item
	add := func(name string, ok bool) { checks = append(checks, Item{name, ok}) }
	if len(runs) == 0 {
		return []Item{{"完成调查", false}}
	}
	report := runs[len(runs)-1].Report
	for _, d := range runs {
		if d.Report.ExecutionStatus != "completed" {
			add("完整交付第 "+fmt.Sprint(d.Report.TurnSeq)+" 轮", false)
		}
	}
	switch f.ID {
	case "prd50-dual-path":
		for _, item := range sc.scoreDual(dir, f, report) {
			checks = append(checks, item)
		}
	case "prd53-multiturn":
		add("四轮业务出站 1 → 0 → 1 → 0", matchCounts(runs, f.Expected["business_queries"], false))
		add("四轮全部调用 2 → 0 → 2 → 0", matchCounts(runs, f.Expected["all_mcp_calls"], true))
		if len(runs) == 4 {
			before := find(runs[1].Report, frontend, latency, "minute")
			newPath := find(runs[2].Report, operator, latency, "minute")
			lastFront := find(report, frontend, latency, "minute")
			lastOper := find(report, operator, latency, "minute")
			dirCard := find(report, operator, latency, "direction")
			add("补查与纠正沿用正确分钟和方向", before.TimeLabel == "09:00" && newPath.Timestamp == before.Timestamp &&
				lastFront.TimeLabel == "09:01" && lastOper.Timestamp == lastFront.Timestamp && dirCard.Value == "下降" &&
				sc.literal(runs[1].Report, before) && sc.literal(runs[2].Report, newPath) && sc.literal(report, lastFront) && sc.literal(report, lastOper))
		}
	case "prd56-peak-followup":
		c := find(report, frontend, latency, "minute")
		add("峰前 09:00 = 13,297.3 µs 且原文可回读", c.TimeLabel == f.Expected["asked_minute"] && number(c, f.Expected["value_us"]) && c.Unit == "µs" && sc.literal(report, c))
		add("追问业务和 MCP 出站均为 0 次", matchCounts(runs, f.Expected["business_queries"], false) && report.Counts.MCPCalls == 0)
	case "prd50-open", "prd56-open":
		p := find(report, frontend, latency, "peak")
		want := contract.Map(f.Expected["frontend_peak"])
		add("frontend 09:01 达峰 96,859.4 µs", p.TimeLabel == want["minute"] && number(p, want["value_us"]) && p.Unit == "µs" && sc.literal(report, p))
		add("frontend 短时尖峰", find(report, frontend, latency, "shape").Value == "短时尖峰")
		maintained := find(report, operator, latency, "shape")
		add("operator 窗内持续高位", maintained.Value == f.Expected["operator"] && len(maintained.References) > 0)
		rate := contract.Map(f.Expected["frontend_request_rate_per_second"])
		before, peak := find(report, frontend, "request_rate", "rate_before_peak"), find(report, frontend, "request_rate", "rate_at_peak")
		add("请求率 09:00 6.68333/s，09:01 0.233333/s", number(before, rate["09:00"]) && number(peak, rate["09:01"]) &&
			before.TimeLabel == "09:00" && peak.TimeLabel == "09:01" && before.Unit == "/s" && peak.Unit == "/s" && sc.literal(report, before) && sc.literal(report, peak))
		samples, _ := contract.Int(p.Coverage["finite_samples"])
		add("窗、采样覆盖及待查缺口", p.Window == f.Window && samples > 0 && len(report.Limitations) > 0)
		add("根因保持未确认", report.RootCauseStatus == "unresolved" && strings.Contains(report.Body, "根因"))
	}
	return checks
}

func (sc scorer) scoreDual(dir string, f fixture, report engine.Report) []Item {
	var expected struct {
		Path struct {
			Targets map[string]struct {
				Item    string
				Peak    int64 `json:"peak_ts"`
				Triplet []any `json:"triplet_us"`
				Shape   string
			}
			Direction string
		}
	}
	if err := decodeFile(dir, f.References["independent-truth"], &expected); err != nil {
		return []Item{{"读取可独立核对的 11 项", false}}
	}
	var checks []Item
	for _, key := range []string{"frontend", "operator"} {
		t, ok := expected.Path.Targets[key]
		if !ok || len(t.Triplet) != 3 {
			return []Item{{"读到双路径独立参考", false}}
		}
		p := find(report, t.Item, latency, "peak")
		checks = append(checks, Item{key + " 峰值分钟", p.Timestamp == t.Peak && sc.literal(report, p)})
		for i, kind := range []string{"peak_before", "peak", "peak_after"} {
			c := find(report, t.Item, latency, kind)
			checks = append(checks, Item{key + " " + kind, number(c, t.Triplet[i]) && c.Unit == "µs" &&
				c.Timestamp == t.Peak+int64(i-1)*60 && c.Window == f.Window && sc.literal(report, c)})
		}
		c := find(report, t.Item, latency, "shape")
		want := t.Shape
		if key == "operator" && strings.Contains(want, "持续高位") {
			want = "窗内持续高位"
		}
		checks = append(checks, Item{key + " 形态", c.Value == want && len(c.References) > 0})
	}
	d := find(report, operator, latency, "direction")
	checks = append(checks, Item{"frontend 达峰时 operator 相邻方向", d.Value == expected.Path.Direction && d.Timestamp == expected.Path.Targets["frontend"].Peak && len(d.References) == 2})
	return checks
}
func find(r engine.Report, server, metric, kind string) archive.EvidenceCard {
	for _, c := range r.VerifiedEvidenceCards {
		if c.Server == server && c.Metric == metric && c.Kind == kind {
			return c
		}
	}
	return archive.EvidenceCard{}
}
func number(c archive.EvidenceCard, want any) bool {
	got, ok := contract.Float(c.Value)
	expected, valid := contract.Float(want)
	return ok && valid && math.Abs(got-expected) <= max(0.000001, math.Abs(expected)*0.000005)
}
func (sc scorer) literal(report engine.Report, c archive.EvidenceCard) bool {
	if c.Pointer == "" || !archive.ValidSourceID(c.SourceID) {
		return false
	}
	for _, meta := range append(slices.Clone(report.Sources), report.Historical...) {
		if meta.ID != c.SourceID {
			continue
		}
		var file []byte
		if sc.store != nil {
			runID := contract.String(meta.Origin["run_id"])
			if runID == "" {
				runID = report.RunID
			}
			turn, err := sc.store.GetRun(context.Background(), sc.owner, runID)
			if err == nil {
				src, readErr := sc.store.ReadOriginal(context.Background(), turn, meta, "")
				if readErr != nil {
					return false
				}
				file = src.Raw
			}
		}
		if file == nil {
			if meta.StorageVersion >= memory.SourceStorageVersion || meta.RawPath == "" {
				return false
			}
			raw, err := os.ReadFile(meta.RawPath)
			if err != nil || archive.Hash(raw) != meta.Hash {
				return false
			}
			file = raw
		}
		candidate, err := archive.Pointer(file, c.Pointer)
		var value any
		return err == nil && contract.Decode(candidate, &value) == nil && fmt.Sprint(value) == fmt.Sprint(c.Value)
	}
	return false
}
func matchCounts(runs []engine.Delivery, expected any, all bool) bool {
	items := contract.List(expected)
	if len(items) != len(runs) {
		return false
	}
	for i, d := range runs {
		actual := d.Report.Counts.BusinessCalls
		if all {
			actual = d.Report.Counts.MCPCalls
		}
		want, ok := contract.Int(items[i])
		if !ok || int64(actual) != want {
			return false
		}
	}
	return true
}
