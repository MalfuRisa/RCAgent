package archive

import (
	"fmt"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

var collections = map[string]string{
	"insights_list_paths": "paths", "insights_query_metrics": "results",
	"insights_generate_dashboard": "results", "insights_metric_history": "metrics",
	"insights_find_anomalies": "checked",
}

func StageFact(s Source) contract.Object {
	field := collections[s.Tool]
	if field == "" || s.Family != "business" {
		return nil
	}
	fact := contract.Object{"source_id": s.ID, "tool": s.Tool, "status": s.Status, "scope": s.Arguments,
		"source_family": s.Family, "read_entry": contract.Object{"source_id": s.ID, "pointer": ""}}
	if s.Origin != nil {
		fact["historical"], fact["origin"] = true, s.Origin
	}
	if s.Status != "ok" {
		return fact
	}
	data := BusinessData(s)
	items, ok := objectList(data[field])
	if !ok {
		return nil
	}
	for _, key := range []string{"subject", "scopeStatus", "error", "gaps", "warnings", "time"} {
		fact[key] = data[key]
	}
	addQueryMeta(fact, contract.Map(data["queryMeta"]))
	base := dataPointer + "/" + field
	fact["collection_pointer"], fact["received_items"] = base, len(items)
	switch field {
	case "paths":
		fact["paths"] = summarize(items, base, 10, "client", "server", "metric", "observationPoint", "resourceRefs")
	case "metrics":
		fact["metrics"] = summarize(items, base, 4, "key", "unit", "stats", "peakAt")
		fact["observation_point"] = "unknown; history filters endpoint names"
		if data["charts"] != nil {
			fact["points_pointer"] = dataPointer + "/charts"
		}
	case "checked":
		anomalies, ok := objectList(data["anomalies"])
		if !ok {
			return nil
		}
		fact["checked"] = summarize(items, base, 16, "datasetId", "metricKey", "rows", "comparedStat", "status")
		fact["anomalies"], fact["anomalies_received"] = anomalies[:min(6, len(anomalies))], len(anomalies)
	case "results":
		panels := []contract.Object{}
		for index, item := range items[:min(4, len(items))] {
			pointer := fmt.Sprintf("%s/%d", base, index)
			rows, ok1 := objectList(item["rows"])
			metrics, ok2 := objectList(item["metrics"])
			if !ok1 || !ok2 {
				return nil
			}
			panel := contract.Object{"dataset_id": item["datasetId"], "rows_received": len(rows), "pointer": pointer,
				"metrics":       summarize(metrics, pointer+"/metrics", 12, "key", "unit"),
				"rows":          summarize(rows, pointer+"/rows", 10, "label", "values"),
				"chart_entries": summarizeCharts(item["charts"], pointer)}
			addQueryMeta(panel, contract.Map(item["queryMeta"]))
			panels = append(panels, panel)
		}
		fact["panels"] = panels
	}
	return fact
}

func objectList(v any) ([]contract.Object, bool) {
	items, ok := v.([]any)
	if !ok {
		return nil, false
	}
	ret := make([]contract.Object, 0, len(items))
	for _, item := range items {
		row := contract.Map(item)
		if row == nil {
			return nil, false
		}
		ret = append(ret, row)
	}
	return ret, true
}

func addQueryMeta(fact, meta contract.Object) {
	for _, key := range []string{"coverage", "comparedStat", "unknowns", "warnings", "backendReported"} {
		fact[key] = meta[key]
	}
	constructed := contract.Map(meta["constructed"])
	requests, _ := objectList(constructed["requests"])
	fact["constructed_requests"] = summarize(requests, "", 3, "source", "interval", "dataSource", "orderBy")
	fact["constructed_filters"] = constructed["appliedFilters"]
}

func summarize(items []contract.Object, pointer string, maxItems int, keys ...string) []contract.Object {
	out := []contract.Object{}
	for index, item := range items[:min(len(items), maxItems)] {
		row := contract.Object{}
		for _, key := range keys {
			row[key] = item[key]
		}
		if pointer != "" {
			row["pointer"] = fmt.Sprintf("%s/%d", pointer, index)
		}
		out = append(out, row)
	}
	return out
}

func summarizeCharts(raw any, pointer string) []contract.Object {
	charts, _ := objectList(raw)
	out := []contract.Object{}
	for index, chart := range charts[:min(4, len(charts))] {
		out = append(out, contract.Object{"metric": chart["metricKey"], "unit": chart["unit"],
			"series_count": len(contract.List(chart["series"])), "pointer": fmt.Sprintf("%s/charts/%d", pointer, index)})
	}
	return out
}
