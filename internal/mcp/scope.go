package mcp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

var businessData = []string{
	"insights_find_anomalies", "insights_query_metrics", "insights_metric_history",
	"insights_drill_system", "insights_generate_dashboard", "insights_list_paths",
}

func IsData(f Family, name string) bool {
	if f == Business {
		return slices.Contains(businessData, name)
	}
	return !slices.Contains(support[Native], name)
}

func fillAssignedTime(w contract.Window, name string, args contract.Object, schema []byte) {
	if _, ok := args["time"]; ok || !w.Valid() || !slices.Contains(businessData, name) {
		return
	}
	var declared contract.Object
	if contract.Decode(schema, &declared) != nil {
		return
	}
	props := contract.Map(contract.Map(contract.Map(declared["properties"])["time"])["properties"])
	if contract.Map(props["start"])["type"] == "integer" && contract.Map(props["end"])["type"] == "integer" {
		args["time"] = contract.Object{"start": w.Start, "end": w.End}
	}
}

func (r *Run) scope(e *execution, name string, args contract.Object) error {
	if e.Family == Business {
		return businessScope(e, name, args, r.main)
	}
	body := contract.Map(args["body"])
	dataset := ""
	switch name {
	case "insights_query_list", "insights_query_metric":
		db, table := contract.String(body["database"]), contract.String(body["table"])
		if !isSafeName(db) || !isSafeName(table) {
			return reject("scope_change_required", "body.database and body.table are required")
		}
		dataset = db + "/" + table
		if err := inside(e.Window, body["time_start"], body["time_end"]); err != nil {
			return err
		}
	case "insights_list_cpu_events":
		if err := inside(e.Window, args["start_time"], args["end_time"]); err != nil {
			return err
		}
	case "insights_get_tags", "insights_describe_query":
		dataset = datasetPair(args["database"], args["table"])
	case "insights_meta_metrics", "insights_meta_tag_values":
		dataset = datasetPair(body["db"], body["table"])
	case "insights_list_tables":
		if e.Dataset != "" && strings.SplitN(e.Dataset, "/", 2)[0] != contract.String(args["database"]) {
			return reject("scope_change_required", "list_tables is limited to the assigned database")
		}
	case "insights_k8s_resource":
		if r.profile == "integrated" {
			query := contract.Map(args["query"])
			for _, kind := range []string{"pod", "node", "cluster"} {
				field := kind + "_id"
				raw := query[field]
				if raw == nil {
					raw = args[field]
				}
				if raw == nil {
					continue
				}
				id, ok := contract.Int(raw)
				if !ok || !r.hasNativeProof(e, kind, id) {
					return reject("identity_evidence_required", field+" requires typed successful Native evidence in this run")
				}
			}
		}
	}
	if dataset != "" && e.Dataset != "" && e.Dataset != dataset {
		return reject("scope_change_required", "native dataset differs from assigned or locked dataset")
	}
	if dataset != "" && e.Dataset == "" && (name == "insights_query_list" || name == "insights_query_metric") {
		e.Dataset = dataset
	}
	return nil
}
func (r *Run) hasNativeProof(e *execution, kind string, id int64) bool {
	for _, sid := range e.SourceIDs {
		if slices.Contains(r.proof[sid][kind], id) {
			return true
		}
	}
	return false
}
func datasetPair(a, b any) string {
	left, right := contract.String(a), contract.String(b)
	if left == "" && right == "" {
		return ""
	}
	return left + "/" + right
}
func inside(assigned contract.Window, a, b any) error {
	w, err := contract.ParseWindow(a, b)
	if err != nil || !assigned.Contains(w) {
		return reject("scope_change_required", "query requires an explicit time within the assigned window")
	}
	return nil
}
func positiveFilter(value any) bool {
	for _, v := range contract.List(value) {
		f := contract.Map(v)
		if (f["op"] == "eq" || f["op"] == "in") && len(contract.List(f["values"])) > 0 {
			return true
		}
	}
	return false
}
func businessScope(e *execution, name string, args contract.Object, main contract.Window) error {
	if !slices.Contains(businessData, name) {
		return nil
	}
	exact := contract.Map(args["time"])
	w, err := contract.ParseWindow(exact["start"], exact["end"])
	assigned := e.Window
	if !assigned.Valid() {
		assigned = main
	}
	if err != nil || !assigned.Valid() || w != assigned {
		return reject("business_scope_required", "use the assigned absolute query window")
	}
	dataset := contract.String(args["datasetId"])
	switch name {
	case "insights_generate_dashboard":
		if args["scopePolicy"] != "require-target" {
			return reject("business_scope_required", "dashboard must use scopePolicy=require-target")
		}
	case "insights_query_metrics":
		plans := contract.List(args["plans"])
		if len(plans) == 0 {
			return reject("business_scope_required", "query_metrics requires scoped plans")
		}
		for _, v := range plans {
			plan := contract.Map(v)
			if !positiveFilter(plan["filters"]) {
				return reject("business_scope_required", "each metric plan needs a positive target filter")
			}
			id := contract.String(plan["datasetId"])
			if id != "" && dataset != "" && id != dataset {
				return reject("business_scope_required", "one dataset per assigned task")
			}
			if id != "" {
				dataset = id
			}
			if err := checkDirection(e, plan["filters"]); err != nil {
				return err
			}
			if id == "app-path" && e.Client != "" && !clientFilter(plan["filters"], e.Client) {
				return reject("business_scope_required", "app-path requires the assigned outbound client filter")
			}
		}
	case "insights_find_anomalies", "insights_list_paths":
		if !positiveFilter(args["filters"]) {
			return reject("business_scope_required", "an explicit target filter is required")
		}
		if err := checkDirection(e, args["filters"]); err != nil {
			return err
		}
	case "insights_metric_history", "insights_drill_system":
		client, server, node := contract.String(args["client"]), contract.String(args["server"]), contract.String(args["node"])
		if client == "" && server == "" && node == "" {
			return reject("business_scope_required", "history or drill requires an explicit node or path")
		}
		if e.Client != "" && client != "" && client != e.Client {
			return reject("business_scope_required", "client differs from assigned path")
		}
		if server != "" && len(e.Servers) > 0 && !slices.Contains(e.Servers, server) {
			return reject("business_scope_required", "server differs from assigned path")
		}
	}
	if dataset != "" && e.Dataset != "" && e.Dataset != dataset {
		return reject("business_scope_required", "business dataset differs from assigned or locked dataset")
	}
	if e.Dataset == "" && dataset != "" {
		e.Dataset = dataset
	}
	return nil
}
func checkDirection(e *execution, filters any) error {
	for _, item := range contract.List(filters) {
		filter := contract.Map(item)
		field := contract.String(filter["field"])
		for _, value := range contract.Strings(filter["values"]) {
			if (field == "auto_service_0" && e.Client != "" && value != e.Client) ||
				(field == "auto_service_1" && len(e.Servers) > 0 && !slices.Contains(e.Servers, value)) {
				return reject("business_scope_required", fmt.Sprintf("filter %s conflicts with the assigned direction", field))
			}
		}
	}
	return nil
}

func clientFilter(filters any, client string) bool {
	for _, value := range contract.List(filters) {
		f := contract.Map(value)
		if f["field"] == "auto_service_0" && (f["op"] == "eq" || f["op"] == "in") && slices.Equal(contract.Strings(f["values"]), []string{client}) {
			return true
		}
	}
	return false
}
