package archive

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// CalcError classifies deterministic calculation validation and guardrail failures.
type CalcError struct {
	Code    string
	Message string
}

func (e *CalcError) Error() string { return e.Message }

// CalcFilter specifies optional value bounds and extreme-point exclusions.
type CalcFilter struct {
	MinValue        *float64 `json:"min_value,omitempty"`
	MaxValue        *float64 `json:"max_value,omitempty"`
	ExcludeHighestN int      `json:"exclude_highest_n,omitempty"`
	ExcludeLowestN  int      `json:"exclude_lowest_n,omitempty"`
}

// CalcOperand identifies either an archived minute sample or a prior calculation.
type CalcOperand struct {
	CalculationID string `json:"calculation_id,omitempty"`
	SourceID      string `json:"source_id,omitempty"`
	Pointer       string `json:"pointer,omitempty"`
}

// CalcRequest defines one audited local calculation over authorized archived series.
type CalcRequest struct {
	Operation    string           `json:"operation"`
	SourceID     string           `json:"source_id,omitempty"`
	Metric       string           `json:"metric,omitempty"`
	Pointer      string           `json:"pointer,omitempty"`
	Window       *contract.Window `json:"window,omitempty"`
	Filter       *CalcFilter      `json:"filter,omitempty"`
	Current      *CalcOperand     `json:"current,omitempty"`
	Baseline     *CalcOperand     `json:"baseline,omitempty"`
	TargetUnit   string           `json:"target_unit,omitempty"`
	AllowPartial bool             `json:"allow_partial,omitempty"`
	WeightedBy   string           `json:"weighted_by,omitempty"`
}

// CalcRef traces an upstream series, excluded point, sample, or prior calculation.
type CalcRef struct {
	Kind          string `json:"kind"`
	SourceID      string `json:"source_id,omitempty"`
	Pointer       string `json:"pointer,omitempty"`
	CalculationID string `json:"calculation_id,omitempty"`
	Timestamp     int64  `json:"timestamp,omitempty"`
	TimeLabel     string `json:"time_label,omitempty"`
	Value         any    `json:"value,omitempty"`
	Unit          string `json:"unit,omitempty"`
}

// CalcResult holds the unrounded value, formatted display value, and full provenance.
type CalcResult struct {
	ExcludedHighest int             `json:"-"`
	ExcludedLowest  int             `json:"-"`
	CalculationID   string          `json:"calculation_id"`
	Operation       string          `json:"operation"`
	Value           float64         `json:"value"`
	DisplayValue    string          `json:"display_value"`
	Unit            string          `json:"unit"`
	RawCount        int             `json:"raw_count"`
	FilteredCount   int             `json:"filtered_count"`
	ExcludedCount   int             `json:"excluded_count"`
	FilterSummary   string          `json:"filter_summary,omitempty"`
	CoverageNote    string          `json:"coverage_note,omitempty"`
	Formula         string          `json:"formula"`
	Window          contract.Window `json:"window,omitempty"`
	Path            Path            `json:"path,omitempty"`
	Metric          string          `json:"metric,omitempty"`
	References      []CalcRef       `json:"references"`
}

// CalcCard is the report-ready summary derived strictly from a verified CalcResult.
type CalcCard struct {
	CalculationID string    `json:"calculation_id"`
	Operation     string    `json:"operation"`
	Path          Path      `json:"path,omitempty"`
	Metric        string    `json:"metric,omitempty"`
	DisplayValue  string    `json:"display_value"`
	Value         float64   `json:"value"`
	Unit          string    `json:"unit"`
	RawCount      int       `json:"raw_count"`
	FilteredCount int       `json:"filtered_count"`
	Formula       string    `json:"formula"`
	CoverageNote  string    `json:"coverage_note,omitempty"`
	References    []CalcRef `json:"references"`
}

// Card projects a CalcResult into its report card representation.
func (r CalcResult) Card() CalcCard {
	return CalcCard{
		CalculationID: r.CalculationID,
		Operation:     r.Operation,
		Path:          r.Path,
		Metric:        r.Metric,
		DisplayValue:  r.DisplayValue,
		Value:         r.Value,
		Unit:          r.Unit,
		RawCount:      r.RawCount,
		FilteredCount: r.FilteredCount,
		Formula:       r.Formula,
		CoverageNote:  r.CoverageNote,
		References:    slices.Clone(r.References),
	}
}

type calcPoint struct {
	sample Sample
	val    float64
}

type resolvedScalar struct {
	value float64
	unit  string
	label string
	path  Path
	met   string
	win   contract.Window
	ref   CalcRef
}

// Calculate performs one deterministic, provenance-preserving local calculation
// over archived series visible to the caller.
func Calculate(a *Archive, visible func(string) bool, authWindow contract.Window, prior map[string]CalcResult, req CalcRequest) (CalcResult, error) {
	switch req.Operation {
	case "sum", "avg", "min", "max":
		return calcAggregate(a, visible, authWindow, req)
	case "delta", "ratio", "change_pct":
		return calcCompare(a, visible, authWindow, prior, req)
	case "convert":
		return calcConvert(a, visible, authWindow, prior, req)
	default:
		return CalcResult{}, &CalcError{Code: "invalid_operation", Message: fmt.Sprintf("不支持的计算操作 %q。", req.Operation)}
	}
}

func calcAggregate(a *Archive, visible func(string) bool, authWindow contract.Window, req CalcRequest) (CalcResult, error) {
	if strings.TrimSpace(req.SourceID) == "" || strings.TrimSpace(req.Metric) == "" {
		return CalcResult{}, &CalcError{Code: "invalid_arguments", Message: "序列聚合计算必须提供 source_id 和 metric。"}
	}
	src, err := visibleSource(a, visible, req.SourceID)
	if err != nil {
		return CalcResult{}, err
	}
	if strings.TrimSpace(req.WeightedBy) != "" {
		return CalcResult{}, &CalcError{Code: "unsupported_aggregation", Message: "请求权重数据缺失：当前仅包含分钟聚合曲线，无法计算请求加权均值。"}
	}
	series, err := resolveTargetSeries(src, req.Metric, req.Pointer)
	if err != nil {
		return CalcResult{}, err
	}
	if isQuantileMetric(series.Metric, series.Expression) {
		return CalcResult{}, &CalcError{Code: "unsupported_aggregation", Message: fmt.Sprintf("指标 %s 属于分位数值，不能将分钟分位数再聚合成 %s。", series.Metric, req.Operation)}
	}
	targetWindow, err := resolveCalcWindow(authWindow, series.Window, req.Window)
	if err != nil {
		return CalcResult{}, err
	}
	raw, covNote, err := extractWindowSamples(series, targetWindow, req.AllowPartial)
	if err != nil {
		return CalcResult{}, err
	}
	filtered, excluded, filterSummary, err := applyCalcFilter(raw, req.Filter)
	if err != nil {
		return CalcResult{}, err
	}
	var filter CalcFilter
	if req.Filter != nil {
		filter = *req.Filter
	}
	val, winner, formula := computeAggregate(req.Operation, filtered, series.Unit)
	unit := canonicalUnit(series.Unit)
	refs := []CalcRef{{
		Kind: "series", SourceID: series.SourceID, Pointer: series.Pointer, Unit: unit,
	}}
	if winner != nil {
		refs = append(refs, CalcRef{
			Kind: "sample", SourceID: series.SourceID, Pointer: winner.sample.Pointer + "/1",
			Timestamp: winner.sample.Time, TimeLabel: formatMinuteLabel(winner.sample.Time, series.OffsetMinutes),
			Value: winner.val, Unit: unit,
		})
	}
	for _, ex := range excluded {
		refs = append(refs, CalcRef{
			Kind: "excluded_sample", SourceID: series.SourceID, Pointer: ex.sample.Pointer + "/1",
			Timestamp: ex.sample.Time, TimeLabel: formatMinuteLabel(ex.sample.Time, series.OffsetMinutes),
			Value: ex.val, Unit: unit,
		})
	}
	return CalcResult{
		Operation:     req.Operation,
		Value:         val,
		DisplayValue:  formatDisplayValue(req.Operation, val),
		Unit:          unit,
		RawCount:      len(raw),
		FilteredCount: len(filtered),
		ExcludedCount: len(excluded), ExcludedHighest: filter.ExcludeHighestN, ExcludedLowest: filter.ExcludeLowestN,
		FilterSummary: filterSummary,
		CoverageNote:  covNote,
		Formula:       formula,
		Window:        targetWindow,
		Path:          series.Path,
		Metric:        series.Metric,
		References:    refs,
	}, nil
}

func visibleSource(a *Archive, visible func(string) bool, sourceID string) (Source, error) {
	if a == nil || strings.TrimSpace(sourceID) == "" {
		return Source{}, &CalcError{Code: "source_not_visible", Message: "来源不可见或不可用。"}
	}
	src, ok := a.Get(sourceID)
	if !ok || (visible != nil && !visible(sourceID)) || src.Status != "ok" {
		return Source{}, &CalcError{Code: "source_not_visible", Message: "来源不可见或不可用。"}
	}
	return src, nil
}

func resolveTargetSeries(src Source, metric, pointer string) (Series, error) {
	all := HistorySeries(src)
	var matches []Series
	for _, s := range all {
		if s.Metric == metric {
			matches = append(matches, s)
		}
	}
	if pointer != "" {
		for _, s := range matches {
			if s.Pointer == pointer {
				return s, nil
			}
		}
		return Series{}, &CalcError{Code: "series_not_found", Message: fmt.Sprintf("未在来源中找到指标 %s 且指针为 %s 的已核实曲线。", metric, pointer)}
	}
	if len(matches) == 0 {
		return Series{}, &CalcError{Code: "series_not_found", Message: fmt.Sprintf("来源中没有可计算的指标 %s 分钟曲线。", metric)}
	}
	if len(matches) > 1 {
		ptrs := make([]string, len(matches))
		for i, s := range matches {
			ptrs[i] = s.Pointer
		}
		return Series{}, &CalcError{Code: "ambiguous_series", Message: fmt.Sprintf("存在 %d 条指标 %s 的候选曲线，请通过 pointer 明确指定：%s。", len(matches), metric, strings.Join(ptrs, ", "))}
	}
	return matches[0], nil
}

func isQuantileMetric(metric, expr string) bool {
	m := strings.ToLower(strings.TrimSpace(metric))
	e := strings.ToLower(strings.TrimSpace(expr))
	if strings.HasPrefix(m, "percentile") || strings.Contains(m, "quantile") ||
		m == "p50" || m == "p75" || m == "p90" || m == "p95" || m == "p99" {
		return true
	}
	return strings.Contains(e, "quantile")
}

func resolveCalcWindow(auth, seriesWin contract.Window, requested *contract.Window) (contract.Window, error) {
	target := auth
	if !target.Valid() {
		target = seriesWin
	}
	if requested != nil {
		if !requested.Valid() {
			return contract.Window{}, &CalcError{Code: "window_out_of_range", Message: "请求的时间窗无效，必须满足 end > start > 0。"}
		}
		if auth.Valid() && !auth.Contains(*requested) {
			return contract.Window{}, &CalcError{Code: "window_out_of_range", Message: "请求的时间窗超出当前任务授权范围，不能擅自缩窗。"}
		}
		target = *requested
	}
	if !seriesWin.Valid() || !seriesWin.Contains(target) {
		return contract.Window{}, &CalcError{Code: "window_out_of_range", Message: "请求的时间窗超出已归档曲线覆盖范围，存在时间缺口，不能擅自缩窗。"}
	}
	return target, nil
}

func extractWindowSamples(series Series, target contract.Window, allowPartial bool) ([]calcPoint, string, error) {
	badPoints := 0
	for t, p := range series.Samples {
		if t >= target.Start && t <= target.End && p.Value == nil {
			badPoints++
		}
	}
	rawSamples := series.In(target)
	if len(rawSamples) == 0 {
		return nil, "", &CalcError{Code: "empty_set", Message: "指定时间窗内没有可用的有效样本。"}
	}
	var points []calcPoint
	for _, s := range rawSamples {
		v, ok := contract.Float(s.Value)
		if !ok {
			badPoints++
			continue
		}
		points = append(points, calcPoint{sample: s, val: v})
	}
	if len(points) == 0 {
		return nil, "", &CalcError{Code: "empty_set", Message: "指定时间窗内没有有限数值样本。"}
	}
	completeFlag, hasComplete := series.Coverage["complete"].(bool)
	explicitFalse := hasComplete && !completeFlag
	missingSteps := false
	if series.Step > 0 && target.End-target.Start >= series.Step {
		expectedMin := int((target.End - target.Start) / series.Step)
		if len(points) < expectedMin {
			missingSteps = true
		}
	}
	if (explicitFalse || missingSteps || badPoints > 0) && !allowPartial {
		return nil, "", &CalcError{Code: "incomplete_coverage", Message: "时间窗内样本不完整或存在缺口/重复无效时间戳；若需按已有样本局部计算，请明确传 allow_partial=true。"}
	}
	var covNote string
	switch {
	case explicitFalse:
		covNote = fmt.Sprintf("coverage.complete=false，已按请求 allow_partial=true 基于局部 %d 个分钟样本计算", len(points))
	case missingSteps || badPoints > 0:
		covNote = fmt.Sprintf("时间窗存在局部缺失或异常点，已按请求 allow_partial=true 基于 %d 个有效样本计算", len(points))
	case hasComplete && completeFlag:
		covNote = fmt.Sprintf("coverage.complete=true，共 %d 个分钟样本", len(points))
	default:
		covNote = fmt.Sprintf("coverage.complete 未声明，按明确的 %d 个分钟样本计算", len(points))
	}
	return points, covNote, nil
}

func applyCalcFilter(raw []calcPoint, f *CalcFilter) ([]calcPoint, []calcPoint, string, error) {
	if f == nil {
		return raw, nil, "无筛选", nil
	}
	if f.ExcludeHighestN < 0 || f.ExcludeLowestN < 0 {
		return nil, nil, "", &CalcError{Code: "invalid_filter", Message: "exclude_highest_n 和 exclude_lowest_n 必须为非负整数。"}
	}
	if f.ExcludeHighestN > 0 && f.ExcludeLowestN > 0 {
		return nil, nil, "", &CalcError{Code: "invalid_filter", Message: "不能同时使用 exclude_highest_n 和 exclude_lowest_n。"}
	}
	if f.MinValue != nil && (math.IsNaN(*f.MinValue) || math.IsInf(*f.MinValue, 0)) {
		return nil, nil, "", &CalcError{Code: "invalid_filter", Message: "filter.min_value 必须为有限数值。"}
	}
	if f.MaxValue != nil && (math.IsNaN(*f.MaxValue) || math.IsInf(*f.MaxValue, 0)) {
		return nil, nil, "", &CalcError{Code: "invalid_filter", Message: "filter.max_value 必须为有限数值。"}
	}
	if f.MinValue != nil && f.MaxValue != nil && *f.MinValue > *f.MaxValue {
		return nil, nil, "", &CalcError{Code: "invalid_filter", Message: "filter.min_value 不能大于 filter.max_value。"}
	}
	var notes []string
	// Step 1: value bounds (inclusive), after time window filter.
	bounded := make([]calcPoint, 0, len(raw))
	for _, pt := range raw {
		if f.MinValue != nil && pt.val < *f.MinValue {
			continue
		}
		if f.MaxValue != nil && pt.val > *f.MaxValue {
			continue
		}
		bounded = append(bounded, pt)
	}
	if f.MinValue != nil {
		notes = append(notes, fmt.Sprintf("value>=%s", trimFloat(*f.MinValue)))
	}
	if f.MaxValue != nil {
		notes = append(notes, fmt.Sprintf("value<=%s", trimFloat(*f.MaxValue)))
	}
	if len(bounded) == 0 {
		return nil, nil, "", &CalcError{Code: "empty_set", Message: "按数值边界筛选后样本为空，不能返回 0。"}
	}
	// Step 2: exclude highest or lowest N with earliest-timestamp tiebreak.
	n := f.ExcludeHighestN
	highest := true
	if f.ExcludeLowestN > 0 {
		n = f.ExcludeLowestN
		highest = false
	}
	if n == 0 {
		return bounded, nil, strings.Join(notes, ", "), nil
	}
	if n >= len(bounded) {
		return nil, nil, "", &CalcError{Code: "empty_set", Message: fmt.Sprintf("排除 %d 个极值后剩余样本数为 0，空集不能计算。", n)}
	}
	order := make([]int, len(bounded))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int {
		a, b := bounded[i], bounded[j]
		if a.val != b.val {
			if highest {
				if a.val > b.val {
					return -1
				}
				return 1
			}
			if a.val < b.val {
				return -1
			}
			return 1
		}
		if a.sample.Time < b.sample.Time {
			return -1
		}
		if a.sample.Time > b.sample.Time {
			return 1
		}
		return 0
	})
	drop := make([]bool, len(bounded))
	excluded := make([]calcPoint, 0, n)
	for _, idx := range order[:n] {
		drop[idx] = true
		excluded = append(excluded, bounded[idx])
	}
	remaining := make([]calcPoint, 0, len(bounded)-n)
	for i, pt := range bounded {
		if !drop[i] {
			remaining = append(remaining, pt)
		}
	}
	if highest {
		notes = append(notes, fmt.Sprintf("排除最高 %d 个点", n))
	} else {
		notes = append(notes, fmt.Sprintf("排除最低 %d 个点", n))
	}
	return remaining, excluded, strings.Join(notes, ", "), nil
}

func computeAggregate(op string, pts []calcPoint, unit string) (float64, *calcPoint, string) {
	sum := 0.0
	winner := pts[0]
	for _, pt := range pts {
		sum += pt.val
		if op == "min" && pt.val < winner.val {
			winner = pt
		} else if op == "max" && pt.val > winner.val {
			winner = pt
		}
	}
	u := canonicalUnit(unit)
	switch op {
	case "sum":
		return sum, nil, fmt.Sprintf("sum(%d points) = %s %s", len(pts), trimFloat(sum), u)
	case "avg":
		avg := sum / float64(len(pts))
		return avg, nil, fmt.Sprintf("%s ÷ %d = %s %s", trimFloat(sum), len(pts), formatDisplayValue(op, avg), u)
	case "min":
		return winner.val, &winner, fmt.Sprintf("min(%d points) = %s %s", len(pts), formatDisplayValue(op, winner.val), u)
	default: // max
		return winner.val, &winner, fmt.Sprintf("max(%d points) = %s %s", len(pts), formatDisplayValue(op, winner.val), u)
	}
}

func calcCompare(a *Archive, visible func(string) bool, authWindow contract.Window, prior map[string]CalcResult, req CalcRequest) (CalcResult, error) {
	if req.Current == nil || req.Baseline == nil {
		return CalcResult{}, &CalcError{Code: "invalid_arguments", Message: "比较类计算必须同时提供 current 和 baseline。"}
	}
	cur, err := resolveScalarOperand(a, visible, authWindow, prior, *req.Current)
	if err != nil {
		return CalcResult{}, err
	}
	base, err := resolveScalarOperand(a, visible, authWindow, prior, *req.Baseline)
	if err != nil {
		return CalcResult{}, err
	}
	curVal, ok := convertUnitValue(cur.value, cur.unit, base.unit)
	if !ok {
		return CalcResult{}, &CalcError{Code: "incompatible_unit", Message: fmt.Sprintf("单位不兼容：无法比较 %q 与 %q。", cur.unit, base.unit)}
	}
	if (req.Operation == "ratio" || req.Operation == "change_pct") && base.value == 0 {
		return CalcResult{}, &CalcError{Code: "division_by_zero", Message: "基准值为 0，无法计算比值或变化百分比。"}
	}
	var val float64
	var unit, formula string
	switch req.Operation {
	case "delta":
		val = curVal - base.value
		unit = canonicalUnit(base.unit)
		formula = fmt.Sprintf("(%s - %s) %s", trimFloat(curVal), trimFloat(base.value), unit)
	case "ratio":
		val = curVal / base.value
		unit = "ratio"
		formula = fmt.Sprintf("%s ÷ %s = %s", trimFloat(curVal), trimFloat(base.value), formatDisplayValue("ratio", val))
	default: // change_pct
		val = (curVal - base.value) / base.value * 100
		unit = "%"
		formula = fmt.Sprintf("(%s - %s) ÷ %s × 100%% = %s%%", trimFloat(curVal), trimFloat(base.value), trimFloat(base.value), formatDisplayValue("change_pct", val))
	}
	path := cur.path
	if path.Server == "" {
		path = base.path
	}
	metric := cur.met
	if metric == "" {
		metric = base.met
	}
	win := cur.win
	if !win.Valid() {
		win = base.win
	}
	return CalcResult{
		Operation:     req.Operation,
		Value:         val,
		DisplayValue:  formatDisplayValue(req.Operation, val),
		Unit:          unit,
		RawCount:      2,
		FilteredCount: 2,
		Formula:       formula,
		Window:        win,
		Path:          path,
		Metric:        metric,
		References:    []CalcRef{cur.ref, base.ref},
	}, nil
}

func calcConvert(a *Archive, visible func(string) bool, authWindow contract.Window, prior map[string]CalcResult, req CalcRequest) (CalcResult, error) {
	if req.Current == nil || strings.TrimSpace(req.TargetUnit) == "" {
		return CalcResult{}, &CalcError{Code: "invalid_arguments", Message: "单位换算必须提供 current 和 target_unit。"}
	}
	cur, err := resolveScalarOperand(a, visible, authWindow, prior, *req.Current)
	if err != nil {
		return CalcResult{}, err
	}
	target := canonicalUnit(req.TargetUnit)
	if !supportedConvertUnit(cur.unit) || !supportedConvertUnit(target) {
		return CalcResult{}, &CalcError{Code: "incompatible_unit", Message: fmt.Sprintf("不支持从 %q 换算到 %q（首期仅支持 µs/ms/s 与 B/KiB/MiB 同类换算）。", cur.unit, req.TargetUnit)}
	}
	converted, ok := convertUnitValue(cur.value, cur.unit, target)
	if !ok {
		return CalcResult{}, &CalcError{Code: "incompatible_unit", Message: fmt.Sprintf("单位维度不匹配：无法从 %q 换算到 %q。", cur.unit, req.TargetUnit)}
	}
	return CalcResult{
		Operation:     req.Operation,
		Value:         converted,
		DisplayValue:  formatDisplayValue(req.Operation, converted),
		Unit:          target,
		RawCount:      1,
		FilteredCount: 1,
		Formula:       fmt.Sprintf("%s %s -> %s %s", trimFloat(cur.value), cur.unit, formatDisplayValue(req.Operation, converted), target),
		Window:        cur.win,
		Path:          cur.path,
		Metric:        cur.met,
		References:    []CalcRef{cur.ref},
	}, nil
}

func resolveScalarOperand(a *Archive, visible func(string) bool, authWindow contract.Window, prior map[string]CalcResult, op CalcOperand) (resolvedScalar, error) {
	if op.CalculationID != "" {
		if prior == nil {
			return resolvedScalar{}, &CalcError{Code: "invalid_operand", Message: fmt.Sprintf("未找到引用的计算结果 %s。", op.CalculationID)}
		}
		prev, ok := prior[op.CalculationID]
		if !ok {
			return resolvedScalar{}, &CalcError{Code: "invalid_operand", Message: fmt.Sprintf("未找到引用的计算结果 %s。", op.CalculationID)}
		}
		return resolvedScalar{
			value: prev.Value,
			unit:  canonicalUnit(prev.Unit),
			label: prev.DisplayValue,
			path:  prev.Path,
			met:   prev.Metric,
			win:   prev.Window,
			ref: CalcRef{
				Kind: "calculation", CalculationID: prev.CalculationID, Value: prev.DisplayValue, Unit: prev.Unit,
			},
		}, nil
	}
	if op.SourceID == "" || op.Pointer == "" {
		return resolvedScalar{}, &CalcError{Code: "invalid_operand", Message: "操作数必须引用有效的 calculation_id 或 source_id + pointer。"}
	}
	src, err := visibleSource(a, visible, op.SourceID)
	if err != nil {
		return resolvedScalar{}, err
	}
	for _, s := range HistorySeries(src) {
		for _, pt := range s.In(s.Window) {
			if authWindow.Valid() && (pt.Time < authWindow.Start || pt.Time > authWindow.End) {
				continue
			}
			if op.Pointer == pt.Pointer || op.Pointer == pt.Pointer+"/1" {
				val, ok := contract.Float(pt.Value)
				if !ok {
					return resolvedScalar{}, &CalcError{Code: "invalid_operand", Message: "引用的样本数值无效。"}
				}
				u := canonicalUnit(s.Unit)
				return resolvedScalar{
					value: val,
					unit:  u,
					label: trimFloat(val),
					path:  s.Path,
					met:   s.Metric,
					win:   s.Window,
					ref: CalcRef{
						Kind: "sample", SourceID: s.SourceID, Pointer: pt.Pointer + "/1",
						Timestamp: pt.Time, TimeLabel: formatMinuteLabel(pt.Time, s.OffsetMinutes),
						Value: val, Unit: u,
					},
				}, nil
			}
		}
	}
	return resolvedScalar{}, &CalcError{Code: "invalid_operand", Message: fmt.Sprintf("无法在来源 %s 中定位可核实的样本指针 %s。", op.SourceID, op.Pointer)}
}

func canonicalUnit(unit string) string {
	u := strings.TrimSpace(unit)
	switch strings.ToLower(u) {
	case "us", "µs", "μs":
		return "µs"
	case "ms":
		return "ms"
	case "s":
		return "s"
	case "b", "byte", "bytes":
		return "B"
	case "kib":
		return "KiB"
	case "mib":
		return "MiB"
	default:
		return u
	}
}

func supportedConvertUnit(unit string) bool {
	switch canonicalUnit(unit) {
	case "µs", "ms", "s", "B", "KiB", "MiB":
		return true
	default:
		return false
	}
}

func convertUnitValue(val float64, from, to string) (float64, bool) {
	cf, ct := canonicalUnit(from), canonicalUnit(to)
	if cf == ct {
		return val, true
	}
	timeScale := map[string]float64{"µs": 1, "ms": 1e3, "s": 1e6}
	if fs, ok1 := timeScale[cf]; ok1 {
		if ts, ok2 := timeScale[ct]; ok2 {
			return val * fs / ts, true
		}
		return 0, false
	}
	byteScale := map[string]float64{"B": 1, "KiB": 1024, "MiB": 1024 * 1024}
	if fs, ok1 := byteScale[cf]; ok1 {
		if ts, ok2 := byteScale[ct]; ok2 {
			return val * fs / ts, true
		}
	}
	return 0, false
}

func formatDisplayValue(op string, val float64) string {
	if math.Abs(val) < 1e-12 {
		val = 0
	}
	if op == "ratio" {
		if math.Abs(val) < 0.0001 && val != 0 {
			return strconv.FormatFloat(val, 'g', 6, 64)
		}
		return fmt.Sprintf("%.4f", val)
	}
	if math.Abs(val) > 0 && math.Abs(val) < 0.01 {
		return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(val, 'f', 6, 64), "0"), ".")
	}
	out := fmt.Sprintf("%.2f", val)
	if out == "-0.00" {
		return "0.00"
	}
	return out
}

func trimFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', 15, 64)
}

func formatMinuteLabel(ts, offsetMinutes int64) string {
	return time.Unix(ts, 0).UTC().Add(time.Duration(offsetMinutes) * time.Minute).Format("15:04")
}
