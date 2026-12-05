package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

type TaskSpec struct {
	ID             string          `json:"task_id"`
	Family         mcp.Family      `json:"family"`
	Question       string          `json:"question"`
	Window         contract.Window `json:"window"`
	Dataset        string          `json:"dataset,omitempty"`
	Client         string          `json:"client,omitempty"`
	Servers        []string        `json:"servers"`
	Tools          []string        `json:"tools"`
	SourceIDs      []string        `json:"source_ids,omitempty"`
	Mode           string          `json:"return_mode"`
	DecisionImpact string          `json:"decision_impact,omitempty"`
}
type TaskResult struct {
	Spec    TaskSpec          `json:"spec"`
	Status  string            `json:"status"`
	Mode    string            `json:"handoff_mode"`
	Sources []string          `json:"source_ids"`
	Facts   []contract.Object `json:"stage_facts"`
	Note    string            `json:"note,omitempty"`
	Error   string            `json:"error,omitempty"`
}

func (t TaskResult) view() contract.Object {
	return contract.Object{"status": t.Status, "task_id": t.Spec.ID, "handoff_mode": t.Mode, "source_ids": t.Sources,
		"stage_facts": t.Facts, "worker_note": t.Note, "error": t.Error}
}

func (r *investigation) authorize(family mcp.Family, args contract.Object) (*TaskSpec, error) {
	t := TaskSpec{ID: contract.ID("task"), Family: family, Question: strings.TrimSpace(contract.String(args["question"])),
		Tools: contract.Strings(args["tools"]), Mode: contract.String(args["return_mode"]), SourceIDs: contract.Strings(args["source_ids"]),
		Dataset: contract.String(args["dataset"]), Window: r.scope.Window, Client: r.card.Client, Servers: contract.Strings(args["servers"]),
		DecisionImpact: contract.String(args["decision_impact"])}
	if existing := contract.String(args["continue_task_id"]); existing != "" {
		if err := r.continuation(&t, existing); err != nil {
			return nil, err
		}
	}
	if t.Mode == "" {
		t.Mode = "first_result"
	}
	if t.Question == "" || len(t.Tools) == 0 || (t.Mode != "first_result" && t.Mode != "answer") {
		return nil, errors.New("请填写子问题、只读工具，返回模式用 first_result 或 answer。")
	}
	if client := contract.String(args["client"]); client != "" {
		if (r.card.Client != "" && client != r.card.Client) || !intent.KnownName(r.input.Question(), client, r.card.Client, r.scope.Resource) {
			return nil, errors.New("客户端必须来自原题或本轮已确认的范围。")
		}
		t.Client = client
	}
	if w := contract.Map(args["window"]); w != nil {
		var err error
		t.Window, err = contract.ParseWindow(w["start"], w["end"])
		if err != nil || !r.scope.Window.Contains(t.Window) {
			return nil, errors.New("任务时间窗需要在主查询窗内。")
		}
	}
	if family == mcp.Business {
		if t.Dataset == "" {
			t.Dataset = r.card.Dataset
		}
		isOpen := r.card.Kind == intent.Open
		if !isOpen && r.card.Dataset != "" && t.Dataset != r.card.Dataset {
			return nil, errors.New("业务任务须使用任务卡指定的数据集。")
		}
		allowed := r.allowedServers()
		for _, name := range t.Servers {
			if !intent.KnownName(r.input.Question(), name, allowed...) {
				return nil, fmt.Errorf("尚未确认的服务 %q", name)
			}
		}
		if len(t.Servers) == 0 {
			if isOpen {
				t.Servers = allowed
			} else {
				t.Servers = slices.Clone(r.card.Servers)
			}
		}
		for _, tool := range t.Tools {
			if tool == "insights_metric_history" && len(t.Servers) == 0 && t.Client != "" {
				return nil, errors.New("请先查询路径清单或窗口排名，以确认目标服务。")
			}
		}
	}
	for _, id := range t.SourceIDs {
		if _, ok := r.archive.Get(id); !ok {
			return nil, errors.New("source_ids 必须来自本轮可访问的证据档案。")
		}
	}
	if err := r.mcp.Register(mcp.Task{ID: t.ID, Family: t.Family, Role: "worker", Window: t.Window, Namespace: r.scope.Namespace,
		Dataset: t.Dataset, Client: t.Client, Servers: t.Servers, Tools: t.Tools, SourceIDs: t.SourceIDs}); err != nil {
		return nil, err
	}
	r.count(func(c *Counts) { c.TasksAccepted++ })
	return &t, nil
}
func (r *investigation) continuation(t *TaskSpec, id string) error {
	for _, prior := range r.tasks {
		old := prior.Spec
		if old.ID != id {
			continue
		}
		if t.Family != old.Family {
			return errors.New("续作须使用原任务的来源。")
		}
		if t.Question == "" {
			t.Question = old.Question
		}
		if t.Dataset == "" {
			t.Dataset = old.Dataset
		}
		if len(t.Servers) == 0 {
			t.Servers = slices.Clone(old.Servers)
		}
		t.Window = old.Window
		t.SourceIDs = append(t.SourceIDs, prior.Sources...)
		if len(t.Tools) == 0 {
			t.Tools = slices.Clone(old.Tools)
		}
		for _, name := range t.Tools {
			if !slices.Contains(old.Tools, name) {
				return errors.New("续作只能使用原任务已登记的工具。")
			}
		}
		return nil
	}
	return errors.New("续作需要本轮已结算任务编号。")
}
func (r *investigation) allowedServers() []string {
	items := slices.Clone(r.card.Servers)
	add := func(s string) {
		if s != "" && !slices.Contains(items, s) {
			items = append(items, s)
		}
	}
	for _, item := range r.archive.All() {
		for _, curve := range archive.HistorySeries(item) {
			if curve.Client == r.card.Client && r.scope.Window == curve.Window {
				add(curve.Server)
			}
		}
		for _, p := range archive.WindowMetrics(item, r.scope.Window, archive.Path{Client: r.card.Client}) {
			add(p.Server)
		}
		if item.Tool == "insights_list_paths" && r.scope.Window.Valid() {
			t := contract.Map(item.Arguments["time"])
			w, err := contract.ParseWindow(t["start"], t["end"])
			if err != nil || w != r.scope.Window {
				continue
			}
			data := archive.BusinessData(item)
			for _, value := range contract.List(data["paths"]) {
				row := contract.Map(value)
				if row["client"] == r.card.Client {
					add(contract.String(row["server"]))
				}
			}
		}
	}
	slices.Sort(items)
	return items
}

type directQuery struct {
	ID   string
	args contract.Object
	plan *mcp.Prepared
}

func (r *investigation) tryDirect() {
	proposal := contract.Object{"dataset": r.card.Dataset, "client": r.card.Client, "servers": r.card.Servers, "metrics": r.card.Metrics}
	query, err := r.authorizeDirect(proposal)
	if err != nil {
		r.emit("direct_unavailable", "planner", contract.Object{"error": err.Error()})
		return
	}
	r.sendDirect(query)
}
func (r *investigation) authorizeDirect(proposal contract.Object) (*directQuery, error) {
	client, dataset := contract.String(proposal["client"]), contract.String(proposal["dataset"])
	servers, metrics := contract.Strings(proposal["servers"]), contract.Strings(proposal["metrics"])
	if client == "" || client != r.card.Client || !r.scope.Window.Valid() || len(metrics) == 0 ||
		!slices.Contains([]string{"app-path", "network-path"}, dataset) || (r.card.Dataset != "" && dataset != r.card.Dataset) ||
		r.card.Granularity == "minute" {
		return nil, errors.New("直查需要已确认的客户端、窗口、路径数据集和窗口统计指标。")
	}
	for _, endpoint := range servers {
		if !intent.KnownName(r.input.Question(), endpoint, r.allowedServers()...) {
			return nil, errors.New("直查服务必须来自原题或已观测路径。")
		}
	}
	for _, metric := range metrics {
		if r.card.Kind != intent.Open && !slices.Contains(r.card.Metrics, metric) {
			return nil, errors.New("直查只能使用任务卡中的指标。")
		}
	}
	filter := func(name string, value any) any {
		return contract.Object{"field": name, "op": "eq", "values": []any{value}}
	}
	filters := []any{filter("auto_service_0", client)}
	if len(servers) == 1 {
		filters = append(filters, filter("auto_service_1", servers[0]))
	}
	if len(servers) > 1 {
		return nil, errors.New("多路径应使用已限定的 Worker 任务。")
	}
	args := contract.Object{"time": contract.Object{"start": r.scope.Window.Start, "end": r.scope.Window.End},
		"plans": []any{contract.Object{"datasetId": dataset, "metrics": stringsList(metrics), "filters": filters, "limit": 10}}, "chartFormat": "auto"}
	id := contract.ID("task")
	if err := r.mcp.Register(mcp.Task{ID: id, Family: mcp.Business, Role: "planner", Window: r.scope.Window,
		Namespace: r.scope.Namespace, Dataset: dataset, Client: client, Servers: servers, Tools: []string{"insights_query_metrics"}}); err != nil {
		return nil, err
	}
	if err := r.mcp.Start(id); err != nil {
		return nil, err
	}
	prepared, err := r.mcp.Prepare(id, "insights_query_metrics", args)
	if err != nil {
		r.mcp.Finish(id)
		return nil, err
	}
	return &directQuery{id, args, prepared}, nil
}
func (r *investigation) sendDirect(q *directQuery) contract.Object {
	defer r.mcp.Finish(q.ID)
	r.count(func(c *Counts) { c.DirectQueries++ })
	source, err := r.fetch(r.evidence, q.ID, "planner", "insights_query_metrics", q.plan)
	if err != nil {
		return failure("direct_unavailable", err.Error())
	}
	return projected(source)
}
func stringsList(names []string) []any {
	list := make([]any, len(names))
	for i, name := range names {
		list[i] = name
	}
	return list
}
