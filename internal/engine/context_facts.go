package engine

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

// VerifiedFact represents one original-verified monitoring observation kept
// separate by source, pointer, object/direction, metric, timestamp/window,
// and unit so identical values across distinct timestamps never collapse.
type VerifiedFact struct {
	FactID    string          `json:"fact_id"`
	Kind      string          `json:"kind"`
	Client    string          `json:"client,omitempty"`
	Server    string          `json:"server,omitempty"`
	Dataset   string          `json:"dataset,omitempty"`
	Metric    string          `json:"metric"`
	Unit      string          `json:"unit,omitempty"`
	Value     any             `json:"value"`
	Timestamp int64           `json:"timestamp,omitempty"`
	TimeLabel string          `json:"time_label,omitempty"`
	Window    contract.Window `json:"window"`
	SourceID  string          `json:"source_id"`
	Pointer   string          `json:"pointer"`
}

func makeFactID(f VerifiedFact) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%d|%d-%d|%s",
		f.SourceID, f.Pointer, f.Client, f.Server, f.Metric, f.Kind, f.Timestamp, f.Window.Start, f.Window.End, f.Unit)
}

func intPair(v any) (int64, int64, bool) {
	if xs, ok := v.([]int); ok && len(xs) == 2 {
		return int64(xs[0]), int64(xs[1]), true
	}
	rng := contract.List(v)
	if len(rng) != 2 {
		return 0, 0, false
	}
	a, ok1 := contract.Int(rng[0])
	b, ok2 := contract.Int(rng[1])
	return a, b, ok1 && ok2
}

func (r *investigation) recordReadFactFromMaterial(read archive.ReadRequest, reply contract.Object) {
	if r == nil || r.archive == nil {
		return
	}
	src, ok := r.archive.Get(read.SourceID)
	if !ok || src.Status != "ok" {
		return
	}
	startIdx, endIdx, ok := intPair(reply["range"])
	if !ok {
		return
	}
	for _, series := range archive.HistorySeries(src) {
		if read.Pointer != series.Pointer && !strings.HasPrefix(read.Pointer, series.Pointer+"/") {
			continue
		}
		if read.Pointer == series.Pointer {
			// Paginated read over the points array: match samples whose index
			// falls inside [startIdx, endIdx).
			for _, pt := range series.In(series.Window) {
				suffix := strings.TrimPrefix(pt.Pointer, series.Pointer+"/")
				idx, err := strconv.ParseInt(suffix, 10, 64)
				if err != nil || idx < startIdx || idx >= endIdx {
					continue
				}
				r.addReadFact(series, pt)
			}
			continue
		}
		// Direct read of a single point or point value.
		for _, pt := range series.In(series.Window) {
			if read.Pointer == pt.Pointer || read.Pointer == pt.Pointer+"/1" {
				r.addReadFact(series, pt)
			}
		}
	}
}

func (r *investigation) addReadFact(series archive.Series, pt archive.Sample) {
	if pt.Value == nil {
		return
	}
	at := time.Unix(pt.Time, 0).UTC().Add(time.Duration(series.OffsetMinutes) * time.Minute)
	f := VerifiedFact{
		Kind:      "minute_sample",
		Client:    series.Client,
		Server:    series.Server,
		Dataset:   series.Dataset,
		Metric:    series.Metric,
		Unit:      series.Unit,
		Value:     pt.Value,
		Timestamp: pt.Time,
		TimeLabel: at.Format("15:04"),
		Window:    series.Window,
		SourceID:  series.SourceID,
		Pointer:   pt.Pointer + "/1",
	}
	f.FactID = makeFactID(f)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.readFacts {
		if existing.FactID == f.FactID {
			return
		}
	}
	r.readFacts = append(r.readFacts, f)
}

type roleReconciler struct {
	inv  *investigation
	role string
	spec TaskSpec
}

func (r *investigation) newRoleReconciler(role string, spec TaskSpec) *roleReconciler {
	return &roleReconciler{inv: r, role: role, spec: spec}
}

func (rec *roleReconciler) visible(id string) bool {
	return rec.role != "worker" || slices.Contains(rec.spec.SourceIDs, id)
}

func (rec *roleReconciler) collectFacts() ([]VerifiedFact, []string) {
	var facts []VerifiedFact
	var invalid []string
	seen := map[string]bool{}

	addVerified := func(f VerifiedFact) {
		if f.SourceID == "" || !rec.visible(f.SourceID) {
			return
		}
		if rec.role == "worker" && len(rec.spec.Servers) > 0 && f.Server != "" && !slices.Contains(rec.spec.Servers, f.Server) {
			return
		}
		if f.Pointer != "" && !verifyScalarFact(rec.inv.archive, f) {
			msg := fmt.Sprintf("%s (%s %s) 原文引用失效或不可读", f.SourceID, f.Server, f.Metric)
			if !slices.Contains(invalid, msg) {
				invalid = append(invalid, msg)
			}
			return
		}
		if f.FactID == "" {
			f.FactID = makeFactID(f)
		}
		if seen[f.FactID] {
			return
		}
		seen[f.FactID] = true
		facts = append(facts, f)
	}

	for _, c := range rec.inv.result.Cards {
		if c.Kind == "shape" || c.Kind == "direction" || c.Kind == "curve" {
			continue
		}
		addVerified(VerifiedFact{
			Kind: c.Kind, Client: c.Client, Server: c.Server, Metric: c.Metric,
			Unit: c.Unit, Value: c.Value, Timestamp: c.Timestamp, TimeLabel: c.TimeLabel,
			Window: c.Window, SourceID: c.SourceID, Pointer: c.Pointer,
		})
	}
	rec.inv.mu.Lock()
	extra := slices.Clone(rec.inv.readFacts)
	rec.inv.mu.Unlock()
	for _, f := range extra {
		addVerified(f)
	}

	slices.SortFunc(facts, func(a, b VerifiedFact) int {
		if a.Client != b.Client {
			return strings.Compare(a.Client, b.Client)
		}
		if a.Server != b.Server {
			return strings.Compare(a.Server, b.Server)
		}
		if a.Metric != b.Metric {
			return strings.Compare(a.Metric, b.Metric)
		}
		if a.Timestamp != b.Timestamp {
			if a.Timestamp < b.Timestamp {
				return -1
			}
			return 1
		}
		return strings.Compare(a.SourceID+a.Pointer, b.SourceID+b.Pointer)
	})
	return facts, invalid
}

func verifyScalarFact(a *archive.Archive, f VerifiedFact) bool {
	if a == nil {
		return false
	}
	src, ok := a.Get(f.SourceID)
	if !ok || src.Status != "ok" {
		return false
	}
	raw, err := archive.Pointer(src.Raw, f.Pointer)
	if err != nil {
		return false
	}
	var decoded any
	if contract.Decode(raw, &decoded) != nil {
		return false
	}
	got, ok1 := contract.Float(decoded)
	want, ok2 := contract.Float(f.Value)
	if ok1 && ok2 {
		return math.Abs(got-want) <= max(1e-9, math.Abs(want)*1e-9)
	}
	return fmt.Sprint(decoded) == fmt.Sprint(f.Value)
}

func (rec *roleReconciler) Consolidate() llm.FactView {
	facts, invalid := rec.collectFacts()
	if len(facts) == 0 && len(invalid) == 0 {
		return llm.FactView{}
	}
	ids := make([]string, 0, len(facts))
	for _, f := range facts {
		ids = append(ids, f.FactID)
	}
	card := contract.Object{
		"kind":           "程序核实事实表",
		"verified_facts": facts,
	}
	if rec.inv.card.Client != "" {
		card["client"] = rec.inv.card.Client
	}
	if rec.inv.scope.Window.Valid() {
		card["window"] = rec.inv.scope.Window
	}
	if rec.role == "worker" {
		return llm.FactView{FactIDs: ids, Card: card}
	}
	if rec.inv.result.Minute > 0 {
		card["aligned_minute"] = rec.inv.result.Minute
		for _, f := range facts {
			if f.Timestamp == rec.inv.result.Minute && f.TimeLabel != "" {
				card["aligned_label"] = f.TimeLabel
				break
			}
		}
		if rec.inv.card.AnchorServer != "" {
			card["aligned_by"] = rec.inv.card.AnchorServer
		}
	}
	if len(rec.inv.result.Conflicts) > 0 {
		card["conflicts"] = rec.inv.result.Conflicts
	}
	missing := slices.Clone(rec.inv.result.Missing)
	for _, gap := range invalid {
		if !slices.Contains(missing, gap) {
			missing = append(missing, gap)
		}
	}
	if len(missing) > 0 {
		card["missing"] = missing
	}
	return llm.FactView{FactIDs: ids, Card: card}
}

func (rec *roleReconciler) FactIDsInMessage(msg llm.Message) []string {
	if msg.Role != "tool" && msg.Role != "user" {
		return nil
	}
	var obj contract.Object
	if contract.Decode([]byte(msg.Content), &obj) != nil {
		return nil
	}
	facts, _ := rec.collectFacts()
	var matched []string
	// Consolidated table or summary card containing verified_facts.
	var list []any
	if v := contract.List(obj["verified_facts"]); len(v) > 0 {
		list = v
	} else if nested := contract.Map(obj["verified_facts"]); nested != nil {
		list = contract.List(nested["verified_facts"])
	}
	for _, item := range list {
		if id := contract.String(contract.Map(item)["fact_id"]); id != "" && !slices.Contains(matched, id) {
			matched = append(matched, id)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	// Tool reply from read_material: match specific read range / pointer.
	sid := contract.String(obj["source_id"])
	ptr := contract.String(obj["pointer"])
	if sid != "" && ptr != "" && obj["items_or_text"] != nil {
		rng := contract.List(obj["range"])
		for _, f := range facts {
			if f.SourceID != sid {
				continue
			}
			if ptr == f.Pointer || strings.TrimSuffix(f.Pointer, "/1") == ptr {
				matched = append(matched, f.FactID)
				continue
			}
			if strings.HasPrefix(f.Pointer, ptr+"/") && len(rng) == 2 {
				startIdx, ok1 := contract.Int(rng[0])
				endIdx, ok2 := contract.Int(rng[1])
				rest := strings.TrimPrefix(f.Pointer, ptr+"/")
				idxStr, _, _ := strings.Cut(rest, "/")
				idx, err := strconv.ParseInt(idxStr, 10, 64)
				if ok1 && ok2 && err == nil && idx >= startIdx && idx < endIdx {
					matched = append(matched, f.FactID)
				}
			}
		}
	}
	return matched
}

var summaryNumber = regexp.MustCompile(`[0-9]`)

// Numeric claims are rendered exclusively from verified archive data.
func (rec *roleReconciler) VerifySummary(summary string) (string, bool) {
	if !summaryNumber.MatchString(summary) {
		return summary, false
	}
	var kept []string
	for _, clause := range strings.FieldsFunc(summary, func(c rune) bool { return c == '。' || c == '；' || c == '\n' }) {
		if !summaryNumber.MatchString(clause) && strings.TrimSpace(clause) != "" {
			kept = append(kept, clause)
		}
	}
	if len(kept) > 0 {
		return strings.Join(kept, "。"), true
	}
	return "具体数值与对齐样本以程序核实事实表为准。", true
}

func (r *investigation) deltaVerifiedFacts(stack *llm.Stack, role string, spec TaskSpec) []VerifiedFact {
	facts, _ := r.newRoleReconciler(role, spec).collectFacts()
	if len(facts) == 0 {
		return nil
	}
	var visible map[string]bool
	if stack != nil {
		visible = stack.VisibleFactIDs()
	}
	var delta []VerifiedFact
	for _, f := range facts {
		if visible != nil && visible[f.FactID] {
			continue
		}
		delta = append(delta, f)
	}
	return delta
}

func (r *investigation) compactFacts(stack *llm.Stack) []contract.Object {
	all := r.archive.All()
	items := make([]contract.Object, 0, len(all))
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
	for _, raw := range all[max(0, len(all)-14):] {
		if inHistory[raw.ID] {
			// Keep a lightweight source index in planner progress without
			// repeating bulky excerpts already settled in history.
			items = append(items, contract.Object{
				"source_id": raw.ID, "tool": raw.Tool, "status": raw.Status,
				"read_entry": contract.Object{"source_id": raw.ID, "pointer": ""},
			})
			continue
		}
		if fact := archive.StageFact(raw); fact != nil {
			items = append(items, fact)
		} else {
			items = append(items, contract.Object{"source_id": raw.ID, "tool": raw.Tool, "status": raw.Status,
				"read_entry": contract.Object{"source_id": raw.ID, "pointer": ""}})
		}
	}
	_ = mcp.Business
	return items
}
