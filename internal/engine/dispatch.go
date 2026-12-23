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
	Targets        []TargetSpec    `json:"targets,omitempty"`
	SharedBrief    contract.Object `json:"shared_brief,omitempty"`
	LocalOnly      bool            `json:"local_only,omitempty"`
}
type TaskResult struct {
	Spec          TaskSpec          `json:"spec"`
	Status        string            `json:"status"`
	Assessment    string            `json:"assessment,omitempty"`
	Mode          string            `json:"handoff_mode"`
	Sources       []string          `json:"source_ids"`
	Facts         []contract.Object `json:"stage_facts"`
	TargetResults []TargetResult    `json:"target_results,omitempty"`
	Findings      []string          `json:"findings,omitempty"`
	Evidence      []WorkerEvidence  `json:"evidence,omitempty"`
	Missing       []string          `json:"missing,omitempty"`
	NextAction    string            `json:"next_action,omitempty"`
	Note          string            `json:"note,omitempty"`
	Error         string            `json:"error,omitempty"`
}

func (t TaskResult) view() contract.Object {
	out := contract.Object{
		"status": t.Status, "assessment": t.Assessment, "task_id": t.Spec.ID,
		"handoff_mode": t.Mode, "source_ids": t.Sources, "stage_facts": t.Facts,
		"worker_note": t.Note, "error": t.Error,
	}
	if len(t.TargetResults) > 0 {
		out["target_results"] = t.TargetResults
	}
	if len(t.Findings) > 0 {
		out["findings"] = t.Findings
	}
	if len(t.Evidence) > 0 {
		out["evidence"] = t.Evidence
	}
	if len(t.Missing) > 0 {
		out["missing"] = t.Missing
	}
	if t.NextAction != "" {
		out["next_action"] = t.NextAction
	}
	return out
}

func (r *investigation) authorize(family mcp.Family, args contract.Object) (*TaskSpec, error) {
	rawTools, toolsPresent := args["tools"]
	var explicitEmptyTools bool
	if toolsPresent {
		if list, ok := rawTools.([]any); ok && len(list) == 0 {
			explicitEmptyTools = true
		} else if list, ok := rawTools.([]string); ok && len(list) == 0 {
			explicitEmptyTools = true
		}
	}
	t := TaskSpec{ID: contract.ID("task"), Family: family, Question: strings.TrimSpace(contract.String(args["question"])),
		Tools: contract.Strings(rawTools), Mode: contract.String(args["return_mode"]), SourceIDs: contract.Strings(args["source_ids"]),
		Dataset: contract.String(args["dataset"]), Window: r.scope.Window, Client: r.card.Client, Servers: contract.Strings(args["servers"]),
		DecisionImpact: contract.String(args["decision_impact"])}
	continued := false
	if existing := contract.String(args["continue_task_id"]); existing != "" {
		if err := r.continuation(&t, existing); err != nil {
			return nil, err
		}
		continued = true
	}
	if t.Mode == "" {
		t.Mode = "first_result"
	}
	if t.Question == "" || (t.Mode != "first_result" && t.Mode != "answer") {
		return nil, errors.New("请填写子问题、只读工具，返回模式用 first_result 或 answer。")
	}
	localAnswer := t.Mode == "answer" && explicitEmptyTools && len(t.Tools) == 0 && len(t.SourceIDs) > 0
	if !localAnswer && len(t.Tools) == 0 {
		return nil, errors.New("请填写子问题、只读工具，返回模式用 first_result 或 answer。纯本地研判需传 return_mode=answer、tools=[] 且附带有效的 source_ids。")
	}
	t.LocalOnly = localAnswer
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
	} else if family == mcp.Native {
		if err := r.checkNativePrerequisites(t); err != nil {
			return nil, err
		}
	}
	explicitSources := len(contract.Strings(args["source_ids"])) > 0
	var filteredSources []string
	for _, id := range t.SourceIDs {
		src, ok := r.archive.Get(id)
		if !ok {
			return nil, errors.New("source_ids 必须来自本轮可访问的证据档案。")
		}
		if !sourceMatchesTask(src, t) {
			if explicitSources && !continued {
				return nil, fmt.Errorf("source_id %s 超出当前任务范围。", id)
			}
			continue
		}
		filteredSources = append(filteredSources, id)
	}
	t.SourceIDs = filteredSources
	if localAnswer && len(t.SourceIDs) == 0 {
		return nil, errors.New("纯本地研判需要至少一个本任务授权范围内的 source_ids。")
	}
	if !explicitSources && !localAnswer && len(t.SourceIDs) == 0 {
		for _, src := range r.archive.All() {
			if sourceMatchesTask(src, t) {
				t.SourceIDs = append(t.SourceIDs, src.ID)
			}
		}
	}
	targets, err := parseTargets(args["targets"], t, r.input, r.card)
	if err != nil {
		return nil, err
	}
	t.Targets = targets
	if len(t.Targets) > 0 && allTargetsUnauthorized(t.Targets) {
		return nil, errors.New("所有目标服务均未确认查询范围，请先确认目标服务。")
	}
	t.SharedBrief = buildSharedBrief(t, r.archive.All(), r.card, r.result)
	if !t.LocalOnly {
		if err := r.ensureMCPOpen(); err != nil {
			return nil, err
		}
		if err := r.mcp.Register(mcp.Task{ID: t.ID, Family: t.Family, Role: "worker", Window: t.Window, Namespace: r.scope.Namespace,
			Dataset: t.Dataset, Client: t.Client, Servers: t.Servers, Tools: t.Tools, SourceIDs: t.SourceIDs}); err != nil {
			return nil, err
		}
	}
	r.count(func(c *Counts) { c.TasksAccepted++ })
	return &t, nil
}

func (r *investigation) checkNativePrerequisites(t TaskSpec) error {
	if r.card.Kind != intent.Open || len(t.SourceIDs) > 0 {
		return nil
	}
	hasResourceQuery := slices.Contains(t.Tools, "insights_list_cpu_events") || slices.Contains(t.Tools, "insights_k8s_resource")
	if !hasResourceQuery {
		return nil
	}
	for _, src := range r.archive.All() {
		if src.Family == string(mcp.Native) && src.Status == "ok" {
			return nil
		}
		for _, p := range archive.ObservedPaths(src, t.Window) {
			if p.HasResourceRefs {
				return nil
			}
		}
	}
	if contract.String(r.input["target_resource"]) != "" && len(r.card.Servers) == 0 && len(r.allowedServers()) > 0 {
		return errors.New("尚未确认服务端到主机/Pod 的资源映射，请先查 Native 元数据或标签候选。")
	}
	return nil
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
		for _, p := range archive.ObservedPaths(item, r.scope.Window) {
			if r.card.Client == "" || p.Client == r.card.Client {
				add(p.Server)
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
	if err := r.ensureMCPOpen(); err != nil {
		return nil, err
	}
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
