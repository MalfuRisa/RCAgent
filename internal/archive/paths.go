package archive

import (
	"fmt"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// ObservedPath represents one full-list observation extracted from
// insights_list_paths, normalizing both string and nested object endpoints.
type ObservedPath struct {
	Client           string `json:"client"`
	Server           string `json:"server"`
	ObservationPoint string `json:"observation_point,omitempty"`
	Metric           string `json:"metric,omitempty"`
	Value            any    `json:"value,omitempty"`
	Unit             string `json:"unit,omitempty"`
	Pointer          string `json:"pointer"`
	HasResourceRefs  bool   `json:"has_resource_refs,omitempty"`
}

// EndpointName reads either a plain endpoint string or a nested {"name": ...}
// endpoint object returned by insights_list_paths.
func EndpointName(v any) string {
	if name := contract.String(v); name != "" {
		return name
	}
	if obj := contract.Map(v); obj != nil {
		return contract.String(obj["name"])
	}
	return ""
}

// ObservedPaths parses every row of an insights_list_paths receipt for the
// given window without truncating to the stage_facts summary size.
func ObservedPaths(s Source, w contract.Window) []ObservedPath {
	if s.Status != "ok" || s.Family != "business" || s.Tool != "insights_list_paths" {
		return nil
	}
	if w.Valid() {
		argWindow := window(s.Arguments["time"])
		if argWindow.Valid() && argWindow != w {
			return nil
		}
	}
	data := BusinessData(s)
	if data == nil {
		return nil
	}
	if w.Valid() {
		dataWindow := window(data["time"])
		if dataWindow.Valid() && dataWindow != w {
			return nil
		}
	}
	rawPaths := contract.List(data["paths"])
	out := make([]ObservedPath, 0, len(rawPaths))
	for i, item := range rawPaths {
		row := contract.Map(item)
		if row == nil {
			continue
		}
		client := EndpointName(row["client"])
		server := EndpointName(row["server"])
		pointer := contract.String(row["sourcePointer"])
		if pointer == "" {
			pointer = fmt.Sprintf("%s/paths/%d", dataPointer, i)
		} else if pointer[0] == '/' && len(dataPointer) > 0 && len(pointer) >= 6 && pointer[:6] == "/paths" {
			pointer = dataPointer + pointer
		}
		m := contract.Map(row["metric"])
		out = append(out, ObservedPath{
			Client:           client,
			Server:           server,
			ObservationPoint: contract.String(row["observationPoint"]),
			Metric:           contract.String(m["key"]),
			Value:            m["value"],
			Unit:             contract.String(m["unit"]),
			Pointer:          pointer,
			HasResourceRefs:  len(contract.List(row["resourceRefs"])) > 0,
		})
	}
	return out
}

// ObservedServers returns sorted distinct observed servers for client in w.
func ObservedServers(sources []Source, w contract.Window, client string) []string {
	var items []string
	for _, s := range sources {
		for _, p := range ObservedPaths(s, w) {
			if client != "" && p.Client != client {
				continue
			}
			if p.Server != "" && !slices.Contains(items, p.Server) {
				items = append(items, p.Server)
			}
		}
	}
	slices.Sort(items)
	return items
}
