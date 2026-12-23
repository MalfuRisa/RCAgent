package archive

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

const dataPointer = "/structuredContent/data"

type Path struct {
	Client string `json:"client"`
	Server string `json:"server"`
}

type SeriesScope struct {
	Window        contract.Window `json:"window"`
	Dataset       string          `json:"dataset"`
	Table         string          `json:"table"`
	Step          int64           `json:"step_seconds"`
	DataSource    string          `json:"data_source"`
	Family        string          `json:"source_family"`
	Route         string          `json:"-"`
	Backend       string          `json:"-"`
	ServerName    string          `json:"-"`
	Version       string          `json:"-"`
	Mode          string          `json:"mode"`
	Metric        string          `json:"metric"`
	Unit          string          `json:"unit"`
	Expression    string          `json:"expression,omitempty"`
	OffsetMinutes int64           `json:"timezone_offset_minutes"`
}

type Sample struct {
	Time    int64  `json:"timestamp"`
	Value   any    `json:"value"`
	Pointer string `json:"pointer"`
}

type Series struct {
	SeriesScope
	Path
	SourceID string           `json:"source_id"`
	Pointer  string           `json:"pointer,omitempty"`
	Samples  map[int64]Sample `json:"-"`
	Coverage contract.Object  `json:"coverage"`
}

// SeriesFact summarizes one verified numeric series or panel metric extracted
// from an archived source. Sources without series yield zero facts.
type SeriesFact struct {
	Client   string          `json:"client"`
	Server   string          `json:"server"`
	Metric   string          `json:"metric"`
	Unit     string          `json:"unit"`
	Window   contract.Window `json:"window"`
	Step     int64           `json:"step_seconds"`
	Pointer  string          `json:"pointer"`
	Samples  int             `json:"samples"`
	Coverage contract.Object `json:"coverage,omitempty"`
}

type EvidenceCard struct {
	Kind string `json:"kind"`
	Path
	Metric     string          `json:"metric"`
	Value      any             `json:"value"`
	Unit       string          `json:"unit"`
	Timestamp  int64           `json:"timestamp,omitempty"`
	TimeLabel  string          `json:"time_label,omitempty"`
	Window     contract.Window `json:"window"`
	Coverage   contract.Object `json:"coverage"`
	SourceID   string          `json:"source_id"`
	Pointer    string          `json:"pointer"`
	References []SampleRef     `json:"references,omitempty"`
}

type SampleRef struct {
	SourceID string `json:"source_id"`
	Pointer  string `json:"pointer"`
}

func BusinessData(s Source) contract.Object {
	if s.Status != "ok" || s.Family != "business" {
		return nil
	}
	var raw contract.Object
	if contract.Decode(s.Raw, &raw) != nil || raw["isError"] == true {
		return nil
	}
	return contract.Map(contract.Map(raw["structuredContent"])["data"])
}

func window(value any) contract.Window {
	v := contract.Map(value)
	start, _ := contract.Int(v["start"])
	end, _ := contract.Int(v["end"])
	return contract.Window{Start: start, End: end}
}

func Endpoints(value any) (Path, bool) {
	var path Path
	targets, ok := value.([]any)
	if !ok {
		return path, false
	}
	for _, target := range targets {
		filter := contract.Map(target)
		values := contract.List(filter["values"])
		if filter["op"] != "eq" || len(values) != 1 || contract.String(values[0]) == "" {
			return Path{}, false
		}
		name := contract.String(values[0])
		switch contract.String(filter["field"]) {
		case "auto_service_0":
			if path.Client != "" {
				return Path{}, false
			}
			path.Client = name
		case "auto_service_1":
			if path.Server != "" {
				return Path{}, false
			}
			path.Server = name
		default:
			return Path{}, false
		}
	}
	return path, true
}

func verifiedPath(meta contract.Object) (Path, bool) {
	path, ok := Endpoints(contract.Map(meta["requested"])["filters"])
	if applied := contract.Map(meta["constructed"])["appliedFilters"]; applied != nil {
		filtered, valid := Endpoints(applied)
		ok = ok && valid && path == filtered
	}
	return path, ok
}

func historyScope(s Source, data contract.Object) (SeriesScope, Path, contract.Object, bool) {
	meta := contract.Map(data["queryMeta"])
	requested := contract.Map(meta["requested"])
	scope := SeriesScope{Window: window(data["time"]), Dataset: contract.String(requested["datasetId"]),
		Family: s.Family, Route: contract.String(s.Context["mcp_url"]), Backend: contract.String(s.Context["configured_backend"]),
		Mode: "path"}
	path, valid := verifiedPath(meta)
	constructed := contract.Map(meta["constructed"])
	requests := contract.List(constructed["requests"])
	if !valid || !scope.Window.Valid() || window(requested["time"]) != scope.Window || path.Server == "" ||
		scope.Dataset == "" || len(requests) != 1 || (scope.Route == "" && scope.Backend == "") {
		return scope, path, nil, false
	}
	if path.Client == "" {
		scope.Mode = "service"
		if constructed["appliedFilters"] == nil {
			return scope, path, nil, false
		}
	}
	if contract.String(s.Arguments["datasetId"]) != scope.Dataset || contract.String(s.Arguments["server"]) != path.Server || contract.String(s.Arguments["client"]) != path.Client ||
		window(s.Arguments["time"]) != scope.Window {
		return scope, path, nil, false
	}
	request := contract.Map(requests[0])
	physical := contract.Map(request["source"])
	db, table := contract.String(physical["database"]), contract.String(physical["table"])
	scope.Step, _ = contract.Int(request["interval"])
	if db == "" || table == "" || scope.Step <= 0 || !slices.Equal(contract.Strings(request["groupBy"]), []string{"toi"}) {
		return scope, path, nil, false
	}
	server := contract.Map(contract.Map(s.Context["server_identity"])["serverInfo"])
	scope.ServerName, scope.Version = contract.String(server["name"]), contract.String(server["version"])
	scope.Table, scope.DataSource = db+"/"+table, contract.String(request["dataSource"])
	scope.OffsetMinutes, _ = contract.Int(contract.Map(data["time"])["tzOffsetMinutes"])
	if scope.OffsetMinutes < -14*60 || scope.OffsetMinutes > 14*60 {
		return scope, path, nil, false
	}
	return scope, path, meta, true
}

func HistorySeries(s Source) []Series {
	if s.Tool != "insights_metric_history" {
		return nil
	}
	data := BusinessData(s)
	scope, path, meta, ok := historyScope(s, data)
	if !ok {
		return nil
	}
	semantics := map[string]string{}
	for _, m := range contract.List(meta["metricSemantics"]) {
		item := contract.Map(m)
		semantics[contract.String(item["metricKey"])] = contract.String(item["expression"])
	}
	var results []Series
	for index, item := range contract.List(data["charts"]) {
		chart := contract.Map(item)
		lines := contract.List(chart["series"])
		scope.Metric, scope.Unit = contract.String(chart["metricKey"]), contract.String(chart["unit"])
		scope.Expression = semantics[scope.Metric]
		if scope.Metric == "" || scope.Unit == "" || len(lines) != 1 ||
			!slices.Contains(contract.Strings(s.Arguments["metrics"]), scope.Metric) {
			continue
		}
		pointer := fmt.Sprintf("%s/charts/%d/series/0/points", dataPointer, index)
		points := parsePoints(contract.List(contract.Map(lines[0])["points"]), pointer, scope)
		results = append(results, Series{scope, path, s.ID, pointer, points, contract.Map(meta["coverage"])})
	}
	return results
}

// ExtractFacts extracts verified numeric facts outside database transactions.
// Index-only sources return an empty slice.
func ExtractFacts(s Source) []SeriesFact {
	if s.Status != "ok" || s.Family != "business" {
		return nil
	}
	var facts []SeriesFact
	for _, series := range HistorySeries(s) {
		facts = append(facts, SeriesFact{
			Client: series.Client, Server: series.Server, Metric: series.Metric, Unit: series.Unit,
			Window: series.Window, Step: series.Step, Pointer: series.Pointer,
			Samples: len(series.In(series.Window)), Coverage: series.Coverage,
		})
	}
	if s.Tool == "insights_query_metrics" {
		w := window(s.Arguments["time"])
		if w.Valid() {
			clients := []string{}
			for _, raw := range contract.List(s.Arguments["plans"]) {
				if p, ok := Endpoints(contract.Map(raw)["filters"]); ok && p.Client != "" && !slices.Contains(clients, p.Client) {
					clients = append(clients, p.Client)
				}
			}
			for _, client := range clients {
				for _, card := range WindowMetrics(s, w, Path{Client: client}) {
					facts = append(facts, SeriesFact{
						Client: card.Client, Server: card.Server, Metric: card.Metric, Unit: card.Unit,
						Window: card.Window, Pointer: card.Pointer, Samples: 1, Coverage: card.Coverage,
					})
				}
			}
		}
	}
	return facts
}

func parsePoints(raw []any, pointer string, scope SeriesScope) map[int64]Sample {
	points := map[int64]Sample{}
	for index, item := range raw {
		pair := contract.List(item)
		if len(pair) != 2 {
			continue
		}
		timestamp, ok := contract.Int(pair[0])
		if !ok || timestamp%1000 != 0 || timestamp/1000 < scope.Window.Start || timestamp/1000 > scope.Window.End {
			continue
		}
		second := timestamp / 1000
		_, repeated := points[second]
		if _, finite := contract.Float(pair[1]); repeated || !finite {
			points[second] = Sample{Time: second}
			continue
		}
		points[second] = Sample{second, pair[1], fmt.Sprintf("%s/%d", pointer, index)}
	}
	return points
}

func (s Series) In(w contract.Window) []Sample {
	points := []Sample{}
	for t, p := range s.Samples {
		if p.Value != nil && t >= w.Start && t <= w.End {
			points = append(points, p)
		}
	}
	slices.SortFunc(points, func(a, b Sample) int {
		if a.Time < b.Time {
			return -1
		}
		if a.Time > b.Time {
			return 1
		}
		return 0
	})
	return points
}

func LabelPath(label string) (Path, bool) {
	subject, _, _ := strings.Cut(label, " @")
	client, server, found := strings.Cut(subject, " → ")
	return Path{client, server}, found && client != "" && server != ""
}
