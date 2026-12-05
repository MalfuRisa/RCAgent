package engine

import (
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
)

func addShape(a *Assessment, c intent.Card, t trace, traces []trace) bool {
	if !shapeCoverage(c, t) {
		return false
	}
	values := make([]float64, 0, len(t.points))
	for _, p := range t.points {
		number, _ := contract.Float(p.Value)
		values = append(values, number)
	}
	slices.Sort(values)
	mid := values[len(values)/2]
	maximum := values[len(values)-1]
	before := t.Samples[t.peak.Time-t.Step]
	after := t.Samples[t.peak.Time+t.Step]
	p, q := contract.Float(before.Value)
	r, s := contract.Float(after.Value)
	if maximum > 0 && maximum >= mid*2 && q && s && p < maximum*0.5 && r < maximum*0.5 {
		addDerived(a, c, t, "shape", t.peak.Time, "短时尖峰", before, t.peak, after)
		return true
	}
	if maximum <= 0 || values[0] < maximum*0.65 || values[len(values)/5] < maximum*0.75 {
		return false
	}
	for _, other := range traces {
		if other.Server == t.Server || other.SeriesScope != t.SeriesScope || !shapeCoverage(c, other) {
			continue
		}
		relative := make([]float64, 0, len(other.points))
		for _, sample := range other.points {
			value, _ := contract.Float(sample.Value)
			relative = append(relative, value)
		}
		slices.Sort(relative)
		if relative[len(relative)/2]*2 >= mid {
			continue
		}
		name := other.Server
		if strings.TrimSpace(name) == "" {
			continue
		}
		card := makeCard(c, t, t.peak, "shape")
		card.Value, card.Unit = "窗内持续高位", ""
		card.Coverage["relative_to"] = name
		card.References = []archive.SampleRef{{SourceID: other.SourceID, Pointer: other.peak.Pointer}}
		card.Pointer = curvePointer(t.peak.Pointer)
		addCard(a, card)
		return true
	}
	return false
}

func shapeCoverage(c intent.Card, t trace) bool {
	span := c.ResolvedWindow.End - c.ResolvedWindow.Start
	expected := 1 + span/t.Step
	return len(t.points) >= 6 && int64(len(t.points))*5 >= expected*4 &&
		t.points[len(t.points)-1].Time-t.points[0].Time >= span*4/5
}

func curvePointer(point string) string {
	path, _, _ := strings.Cut(point, "/points/")
	return path + "/points"
}
