package archive

import (
	"fmt"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// WindowMetrics verifies the filter and interval echoed by the backend before
// referencing any value in a window-aggregated business panel.
func WindowMetrics(s Source, w contract.Window, subject Path) []EvidenceCard {
	if s.Tool != "insights_query_metrics" || window(s.Arguments["time"]) != w {
		return nil
	}
	data := BusinessData(s)
	var cards []EvidenceCard
	for index, result := range contract.List(data["results"]) {
		block := contract.Map(result)
		meta := contract.Map(block["queryMeta"])
		request := contract.Map(meta["requested"])
		path, ok := verifiedPath(meta)
		dataset := contract.String(block["datasetId"])
		if !ok || window(request["time"]) != w || window(block["window"]) != w || dataset == "" ||
			dataset != contract.String(request["datasetId"]) || !askedPanel(s, dataset, path) ||
			path.Client != subject.Client || (path.Server != "" && subject.Server != "" && path.Server != subject.Server) {
			continue
		}
		for rowIndex, item := range contract.List(block["rows"]) {
			row := contract.Map(item)
			observed, ok := LabelPath(contract.String(row["label"]))
			if !ok || observed.Client != subject.Client || (subject.Server != "" && observed.Server != subject.Server) ||
				(path.Server != "" && observed.Server != path.Server) {
				continue
			}
			for _, m := range contract.List(block["metrics"]) {
				metric := contract.Map(m)
				key, unit := contract.String(metric["key"]), contract.String(metric["unit"])
				values := contract.Map(contract.Map(row["values"])[key])
				if key == "" || unit == "" {
					continue
				}
				for _, stat := range []string{"min", "max", "avg", "last", "sum", "value"} {
					value := values[stat]
					if _, ok := contract.Float(value); !ok {
						continue
					}
					pointer := fmt.Sprintf("%s/results/%d/rows/%d/values/%s/%s", dataPointer, index, rowIndex, EscapePointer(key), stat)
					cards = append(cards, EvidenceCard{Kind: "window_" + stat, Path: observed, Metric: key, Value: value, Unit: unit,
						Window: w, Coverage: contract.Map(meta["coverage"]), SourceID: s.ID, Pointer: pointer})
				}
			}
		}
	}
	return cards
}

func askedPanel(s Source, dataset string, path Path) bool {
	for _, item := range contract.List(s.Arguments["plans"]) {
		plan := contract.Map(item)
		p, valid := Endpoints(plan["filters"])
		if valid && p == path && plan["datasetId"] == dataset {
			return true
		}
	}
	return false
}
