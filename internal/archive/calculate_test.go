package archive

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func loadRecordedFrontendSource(t *testing.T) (*Archive, Source, contract.Window) {
	t.Helper()
	path := filepath.Join("..", "testdata", "frontend.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Open(t.TempDir(), Event{}, NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Journal.Close() })

	w := contract.Window{Start: 1795479360, End: 1795482960}
	src, err := a.Store(Meta{
		Family:  "business",
		Tool:    "insights_metric_history",
		Status:  "ok",
		QueryID: "q_front",
		Context: contract.Object{"mcp_url": "http://recorded", "configured_backend": "kylin"},
		Arguments: contract.Object{
			"client":    "test-client",
			"server":    "frontend",
			"datasetId": "app-path",
			"metrics":   []any{"server_response_time", "percentile95", "percentile99", "request_rate"},
			"time":      w,
		},
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return a, src, w
}

func makeSyntheticHistorySource(t *testing.T, a *Archive, server string, w contract.Window, pts [][]any, coverage contract.Object, multi bool) Source {
	t.Helper()
	charts := []any{
		contract.Object{
			"metricKey": "server_response_time",
			"unit":      "µs",
			"series":    []any{contract.Object{"points": pts}},
		},
	}
	if multi {
		charts = append(charts, contract.Object{
			"metricKey": "server_response_time",
			"unit":      "µs",
			"series":    []any{contract.Object{"points": pts}},
		})
	}
	raw, err := contract.JSON(contract.Object{
		"isError": false,
		"structuredContent": contract.Object{
			"data": contract.Object{
				"time": contract.Object{"start": w.Start, "end": w.End, "tzOffsetMinutes": 480},
				"queryMeta": contract.Object{
					"coverage": coverage,
					"requested": contract.Object{
						"datasetId": "app-path",
						"time":      w,
						"filters": []any{
							contract.Object{"field": "auto_service_0", "op": "eq", "values": []any{"client"}},
							contract.Object{"field": "auto_service_1", "op": "eq", "values": []any{server}},
						},
					},
					"constructed": contract.Object{
						"requests": []any{contract.Object{
							"interval":   60,
							"groupBy":    []any{"toi"},
							"dataSource": "kylin",
							"source":     contract.Object{"database": "db", "table": "tbl"},
						}},
						"appliedFilters": []any{
							contract.Object{"field": "auto_service_0", "op": "eq", "values": []any{"client"}},
							contract.Object{"field": "auto_service_1", "op": "eq", "values": []any{server}},
						},
					},
				},
				"charts": charts,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	src, err := a.Store(Meta{
		Family:  "business",
		Tool:    "insights_metric_history",
		Status:  "ok",
		Context: contract.Object{"mcp_url": "http://test"},
		Arguments: contract.Object{
			"client":    "client",
			"server":    server,
			"datasetId": "app-path",
			"metrics":   []any{"server_response_time"},
			"time":      w,
		},
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func assertCalcErrorCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected CalcError code %q, got nil", code)
	}
	var ce *CalcError
	if !errors.As(err, &ce) {
		t.Fatalf("expected *CalcError, got %T: %v", err, err)
	}
	if ce.Code != code {
		t.Fatalf("expected error code %q, got %q (%s)", code, ce.Code, ce.Message)
	}
}

func TestCalculateRecordedFrontendFollowupCheckpoints(t *testing.T) {
	a, src, w := loadRecordedFrontendSource(t)
	ptr := "/structuredContent/data/charts/0/series/0/points"

	prior := map[string]CalcResult{}
	// Step 1: unfiltered avg over 61 points -> 201066.973 / 61 = 3296.18 µs
	r1, err := Calculate(a, nil, w, prior, CalcRequest{
		Operation: "avg",
		SourceID:  src.ID,
		Metric:    "server_response_time",
	})
	if err != nil {
		t.Fatalf("step 1 avg failed: %v", err)
	}
	r1.CalculationID = "calc_1"
	prior["calc_1"] = r1
	if r1.RawCount != 61 || r1.FilteredCount != 61 || r1.Unit != "µs" {
		t.Fatalf("unexpected counts/unit: %+v", r1)
	}
	if r1.DisplayValue != "3296.18" {
		t.Fatalf("expected baseline DisplayValue 3296.18, got %q (raw=%v)", r1.DisplayValue, r1.Value)
	}
	if math.Abs(r1.Value-(201066.973/61.0)) > 1e-6 {
		t.Fatalf("expected raw avg ~%v, got %v", 201066.973/61.0, r1.Value)
	}
	if !strings.Contains(r1.CoverageNote, "coverage.complete 未声明") {
		t.Fatalf("unexpected coverage note: %q", r1.CoverageNote)
	}

	// Step 2: exclude highest 3 points (09:01, 09:03, 09:00) -> 58 points, 19327.673 / 58 = 333.24 µs
	r2, err := Calculate(a, nil, w, prior, CalcRequest{
		Operation: "avg",
		SourceID:  src.ID,
		Metric:    "server_response_time",
		Pointer:   ptr,
		Filter:    &CalcFilter{ExcludeHighestN: 3},
	})
	if err != nil {
		t.Fatalf("step 2 filtered avg failed: %v", err)
	}
	r2.CalculationID = "calc_2"
	prior["calc_2"] = r2
	if r2.RawCount != 61 || r2.FilteredCount != 58 || r2.ExcludedCount != 3 {
		t.Fatalf("unexpected step 2 counts: %+v", r2)
	}
	if r2.DisplayValue != "333.24" {
		t.Fatalf("expected filtered DisplayValue 333.24, got %q (raw=%v)", r2.DisplayValue, r2.Value)
	}
	var excludedLabels []string
	for _, ref := range r2.References {
		if ref.Kind == "excluded_sample" {
			excludedLabels = append(excludedLabels, ref.TimeLabel)
		}
	}
	if strings.Join(excludedLabels, ",") != "09:01,09:03,09:00" {
		t.Fatalf("expected excluded points 09:01,09:03,09:00, got %v", excludedLabels)
	}

	// Step 3: change_pct using full unrounded intermediate floats -> -89.89%
	r3, err := Calculate(a, nil, w, prior, CalcRequest{
		Operation: "change_pct",
		Current:   &CalcOperand{CalculationID: "calc_2"},
		Baseline:  &CalcOperand{CalculationID: "calc_1"},
	})
	if err != nil {
		t.Fatalf("step 3 change_pct failed: %v", err)
	}
	if r3.DisplayValue != "-89.89" || r3.Unit != "%" {
		t.Fatalf("expected -89.89%%, got %s %s", r3.DisplayValue, r3.Unit)
	}
	// Verify unrounded intermediates were used rather than rounded 333.24 / 3296.18.
	wantPct := ((19327.673 / 58.0) - (201066.973 / 61.0)) / (201066.973 / 61.0) * 100.0
	if math.Abs(r3.Value-wantPct) > 1e-6 {
		t.Fatalf("intermediate rounding leaked: got %v, want %v", r3.Value, wantPct)
	}
}

func TestCalculateFilterOrderingTiebreakCompareAndConvert(t *testing.T) {
	a, err := Open(t.TempDir(), Event{}, NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Journal.Close()

	// 5 points with ties at 500 at 08:01 and 08:03, plus outlier 2000 excluded by max_value before extreme exclusion.
	base := int64(1700000040) // 60s aligned
	pts := [][]any{
		{base * 1000, 100.0},
		{(base + 60) * 1000, 500.0},
		{(base + 120) * 1000, 200.0},
		{(base + 180) * 1000, 500.0},
		{(base + 240) * 1000, 2000.0},
	}
	w := contract.Window{Start: base, End: base + 240}
	src := makeSyntheticHistorySource(t, a, "svc", w, pts, contract.Object{"complete": true}, false)

	minBound := 100.0
	maxBound := 500.0
	// Order: time -> bounds [100, 500] removes 2000 -> exclude highest 1 excludes earliest tie (base+60) leaving 100, 200, 500 -> sum=800.
	resSum, err := Calculate(a, nil, w, nil, CalcRequest{
		Operation: "sum",
		SourceID:  src.ID,
		Metric:    "server_response_time",
		Filter:    &CalcFilter{MinValue: &minBound, MaxValue: &maxBound, ExcludeHighestN: 1},
	})
	if err != nil {
		t.Fatalf("filtered sum failed: %v", err)
	}
	if resSum.FilteredCount != 3 || resSum.Value != 800 {
		t.Fatalf("expected 3 samples summing to 800, got %+v", resSum)
	}
	var exTS int64
	for _, ref := range resSum.References {
		if ref.Kind == "excluded_sample" {
			exTS = ref.Timestamp
		}
	}
	if exTS != base+60 {
		t.Fatalf("tiebreak should exclude earliest tied point %d, got %d", base+60, exTS)
	}

	// Delta & ratio between verified sample points, plus convert (µs -> ms and B -> KiB).
	resDelta, err := Calculate(a, nil, w, nil, CalcRequest{
		Operation: "delta",
		Current:   &CalcOperand{SourceID: src.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/4/1"},
		Baseline:  &CalcOperand{SourceID: src.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/1/1"},
	})
	if err != nil || resDelta.Value != 1500 || resDelta.Unit != "µs" {
		t.Fatalf("unexpected delta: %+v, err=%v", resDelta, err)
	}
	resRatio, err := Calculate(a, nil, w, nil, CalcRequest{
		Operation: "ratio",
		Current:   &CalcOperand{SourceID: src.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/1/1"},
		Baseline:  &CalcOperand{SourceID: src.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/0"},
	})
	if err != nil || resRatio.Value != 5 || resRatio.DisplayValue != "5.0000" {
		t.Fatalf("unexpected ratio: %+v, err=%v", resRatio, err)
	}
	prior := map[string]CalcResult{"c_sum": {CalculationID: "c_sum", Value: 2500, DisplayValue: "2500.00", Unit: "µs"}}
	resConv, err := Calculate(a, nil, w, prior, CalcRequest{
		Operation:  "convert",
		Current:    &CalcOperand{CalculationID: "c_sum"},
		TargetUnit: "ms",
	})
	if err != nil || resConv.Value != 2.5 || resConv.DisplayValue != "2.50" || resConv.Unit != "ms" {
		t.Fatalf("unexpected µs->ms convert: %+v, err=%v", resConv, err)
	}
	prior["c_bytes"] = CalcResult{CalculationID: "c_bytes", Value: 2048, DisplayValue: "2048.00", Unit: "B"}
	resBytes, err := Calculate(a, nil, w, prior, CalcRequest{
		Operation:  "convert",
		Current:    &CalcOperand{CalculationID: "c_bytes"},
		TargetUnit: "KiB",
	})
	if err != nil || resBytes.Value != 2 || resBytes.Unit != "KiB" {
		t.Fatalf("unexpected B->KiB convert: %+v, err=%v", resBytes, err)
	}
}

func TestConversionCannotReadOutsideAuthorizedWindow(t *testing.T) {
	a, src, w := loadRecordedFrontendSource(t)
	w.Start += 60
	_, err := Calculate(a, nil, w, nil, CalcRequest{Operation: "convert", TargetUnit: "ms", Current: &CalcOperand{SourceID: src.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/0/1"}})
	assertCalcErrorCode(t, err, "invalid_operand")
}

func TestCalculateGuardrailsAndNegativeCases(t *testing.T) {
	a, recSrc, w := loadRecordedFrontendSource(t)

	// 1. Weighted mean without weights rejected.
	_, err := Calculate(a, nil, w, nil, CalcRequest{
		Operation:  "avg",
		SourceID:   recSrc.ID,
		Metric:     "server_response_time",
		WeightedBy: "request_count",
	})
	assertCalcErrorCode(t, err, "unsupported_aggregation")

	// 2. Re-aggregating minute percentile95/percentile99 rejected.
	_, err = Calculate(a, nil, w, nil, CalcRequest{
		Operation: "avg",
		SourceID:  recSrc.ID,
		Metric:    "percentile95",
	})
	assertCalcErrorCode(t, err, "unsupported_aggregation")

	// 3. Window out of range rejected without silent shrinking.
	tooWide := contract.Window{Start: w.Start - 600, End: w.End}
	_, err = Calculate(a, nil, w, nil, CalcRequest{
		Operation: "avg",
		SourceID:  recSrc.ID,
		Metric:    "server_response_time",
		Window:    &tooWide,
	})
	assertCalcErrorCode(t, err, "window_out_of_range")

	// 4. Incompatible unit in convert & compare rejected.
	_, err = Calculate(a, nil, w, nil, CalcRequest{
		Operation: "change_pct",
		Current:   &CalcOperand{SourceID: recSrc.ID, Pointer: "/structuredContent/data/charts/3/series/0/points/45/1"}, // request_rate (/s)
		Baseline:  &CalcOperand{SourceID: recSrc.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/45/1"}, // latency (µs)
	})
	assertCalcErrorCode(t, err, "incompatible_unit")
	_, err = Calculate(a, nil, w, nil, CalcRequest{
		Operation:  "convert",
		Current:    &CalcOperand{SourceID: recSrc.ID, Pointer: "/structuredContent/data/charts/3/series/0/points/45/1"},
		TargetUnit: "ms",
	})
	assertCalcErrorCode(t, err, "incompatible_unit")

	// 5. Unauthorized source does not leak existence vs missing source.
	deny := func(string) bool { return false }
	_, errUnauth := Calculate(a, deny, w, nil, CalcRequest{
		Operation: "avg",
		SourceID:  recSrc.ID,
		Metric:    "server_response_time",
	})
	_, errMissing := Calculate(a, nil, w, nil, CalcRequest{
		Operation: "avg",
		SourceID:  "source_does_not_exist",
		Metric:    "server_response_time",
	})
	assertCalcErrorCode(t, errUnauth, "source_not_visible")
	assertCalcErrorCode(t, errMissing, "source_not_visible")
	if errUnauth.Error() != errMissing.Error() {
		t.Fatalf("unauthorized error leaked existence: unauth=%q missing=%q", errUnauth.Error(), errMissing.Error())
	}

	// 6. Synthetic checks: zero division, empty set, conflicting filters, incomplete coverage, ambiguous series.
	base := int64(1700000040)
	synWin := contract.Window{Start: base, End: base + 120}
	zeroSrc := makeSyntheticHistorySource(t, a, "z", synWin, [][]any{
		{base * 1000, 0.0},
		{(base + 60) * 1000, 10.0},
		{(base + 120) * 1000, 20.0},
	}, contract.Object{"complete": true}, false)

	_, err = Calculate(a, nil, synWin, nil, CalcRequest{
		Operation: "change_pct",
		Current:   &CalcOperand{SourceID: zeroSrc.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/1/1"},
		Baseline:  &CalcOperand{SourceID: zeroSrc.ID, Pointer: "/structuredContent/data/charts/0/series/0/points/0/1"},
	})
	assertCalcErrorCode(t, err, "division_by_zero")

	_, err = Calculate(a, nil, synWin, nil, CalcRequest{
		Operation: "avg",
		SourceID:  zeroSrc.ID,
		Metric:    "server_response_time",
		Filter:    &CalcFilter{ExcludeHighestN: 3},
	})
	assertCalcErrorCode(t, err, "empty_set")

	_, err = Calculate(a, nil, synWin, nil, CalcRequest{
		Operation: "avg",
		SourceID:  zeroSrc.ID,
		Metric:    "server_response_time",
		Filter:    &CalcFilter{ExcludeHighestN: 1, ExcludeLowestN: 1},
	})
	assertCalcErrorCode(t, err, "invalid_filter")

	partialSrc := makeSyntheticHistorySource(t, a, "p", synWin, [][]any{
		{base * 1000, 10.0},
		{(base + 60) * 1000, 20.0},
	}, contract.Object{"complete": false}, false)
	_, err = Calculate(a, nil, synWin, nil, CalcRequest{
		Operation: "avg",
		SourceID:  partialSrc.ID,
		Metric:    "server_response_time",
	})
	assertCalcErrorCode(t, err, "incomplete_coverage")
	okPartial, err := Calculate(a, nil, synWin, nil, CalcRequest{
		Operation:    "avg",
		SourceID:     partialSrc.ID,
		Metric:       "server_response_time",
		AllowPartial: true,
	})
	if err != nil || okPartial.Value != 15 {
		t.Fatalf("allow_partial failed: %+v, err=%v", okPartial, err)
	}

	ambigSrc := makeSyntheticHistorySource(t, a, "m", synWin, [][]any{
		{base * 1000, 10.0},
		{(base + 60) * 1000, 20.0},
	}, contract.Object{"complete": true}, true)
	_, err = Calculate(a, nil, synWin, nil, CalcRequest{
		Operation: "avg",
		SourceID:  ambigSrc.ID,
		Metric:    "server_response_time",
	})
	assertCalcErrorCode(t, err, "ambiguous_series")
}
