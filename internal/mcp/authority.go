package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

var nativeReads = []string{
	"insights_system_version", "insights_list_databases", "insights_list_tables", "insights_get_tags",
	"insights_meta_metrics", "insights_list_cpu_events", "insights_k8s_resource", "insights_k8s_node_ids",
	"insights_query_metric", "insights_describe_query", "insights_meta_tag_values", "insights_query_list",
	"insights_flow_log_detail", "insights_app_log_detail",
}
var businessReads = []string{
	"insights_status", "insights_catalog", "insights_find_anomalies", "insights_query_metrics",
	"insights_metric_history", "insights_drill_system", "insights_generate_dashboard", "insights_kb_search",
	"insights_list_briefs", "insights_get_brief", "insights_list_reports", "insights_get_report",
	"insights_conclude", "insights_list_paths",
}

func ReadTools(f Family) []string {
	switch f {
	case Native:
		return slices.Clone(nativeReads)
	case Business:
		return slices.Clone(businessReads)
	}
	return nil
}

var support = map[Family][]string{
	Business: {"insights_status", "insights_catalog"},
	Native: {"insights_system_version", "insights_list_databases", "insights_list_tables", "insights_get_tags",
		"insights_meta_metrics", "insights_meta_tag_values", "insights_describe_query"},
}

type Rejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Rejection) Error() string      { return e.Code + ": " + e.Message }
func reject(code, message string) error { return &Rejection{code, message} }

type Task struct {
	ID        string
	Family    Family
	Role      string
	Window    contract.Window
	Namespace string
	Dataset   string
	Client    string
	Servers   []string
	Tools     []string
	SourceIDs []string
}
type execution struct {
	Task
	allowed    map[string]bool
	active     bool
	started    bool
	directSent bool
}

type compiled struct {
	Tool
	schema *jsonschema.Schema
}

type Run struct {
	profile    string
	main       contract.Window
	namespaces []string
	slots      chan struct{}
	transports map[Family]Transport
	mu          sync.Mutex
	defs        map[Family]map[string]compiled
	tasks       map[string]*execution
	proof       map[string]map[string][]int64
	activeSlots int
	peakSlots   int
}

func NewRun(profile string, w contract.Window, namespaces []string, transports map[Family]Transport, slots chan struct{}) *Run {
	if slots == nil {
		slots = make(chan struct{}, 8)
	}
	return &Run{profile: profile, main: w, namespaces: slices.Clone(namespaces), slots: slots,
		transports: maps.Clone(transports), defs: map[Family]map[string]compiled{},
		tasks: map[string]*execution{}, proof: map[string]map[string][]int64{}}
}

func (r *Run) Open(ctx context.Context) error {
	var errs error
	for _, f := range []Family{Native, Business} {
		t := r.transports[f]
		if t == nil || (r.profile != string(f) && r.profile != "integrated") {
			continue
		}
		tools, err := t.Open(ctx)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("%s discovery: %w", f, err))
			continue
		}
		defs := map[string]compiled{}
		whitelist := ReadTools(f)
		for _, tool := range tools {
			if !slices.Contains(whitelist, tool.Name) {
				continue
			}
			compiler := jsonschema.NewCompiler()
			compiler.LoadURL = func(string) (io.ReadCloser, error) {
				return nil, errors.New("external schema references are unsupported")
			}
			const url = "https://rcagent.invalid/tool.schema.json"
			err = compiler.AddResource(url, bytes.NewReader(tool.InputSchema))
			if err == nil {
				var schema *jsonschema.Schema
				schema, err = compiler.Compile(url)
				if err == nil {
					defs[tool.Name] = compiled{tool, schema}
				}
			}
			if err != nil {
				errs = errors.Join(errs, fmt.Errorf("%s schema: %w", tool.Name, err))
			}
		}
		r.mu.Lock()
		r.defs[f] = defs
		r.mu.Unlock()
	}
	if len(r.Definitions(Native))+len(r.Definitions(Business)) == 0 {
		return errors.Join(errors.New("no permitted MCP tools discovered"), errs)
	}
	return nil
}

func (r *Run) Close(ctx context.Context) error {
	var err error
	for _, t := range r.transports {
		err = errors.Join(err, t.Close(ctx))
	}
	return err
}

func (r *Run) Definitions(f Family) map[string]Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	items := map[string]Tool{}
	for name, d := range r.defs[f] {
		items[name] = d.Tool
	}
	return items
}

func (r *Run) Identity(f Family) contract.Object {
	if t, ok := r.transports[f].(interface{ Identity() contract.Object }); ok {
		return t.Identity()
	}
	return nil
}

func (r *Run) Register(t Task) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.ID == "" || r.tasks[t.ID] != nil || (t.Role != "worker" && t.Role != "planner") {
		return reject("execution_context_required", "task must have a unique run-issued identity")
	}
	if t.Namespace != "" && len(r.namespaces) > 0 && !slices.Contains(r.namespaces, "*") && !slices.Contains(r.namespaces, t.Namespace) {
		return reject("scope_change_required", "namespace is outside the configured scope")
	}
	if t.Window.Valid() && r.main.Valid() && !r.main.Contains(t.Window) {
		return reject("scope_change_required", "task expands the main window")
	}
	if len(t.Tools) == 0 {
		return reject("tool_not_allowed", "select at least one discovered read tool")
	}
	allowed := map[string]bool{}
	for _, name := range t.Tools {
		if _, ok := r.defs[t.Family][name]; !ok {
			return reject("tool_not_allowed", "tool was not discovered in the assigned family: "+name)
		}
		allowed[name] = true
	}
	if t.Role == "worker" {
		for _, name := range support[t.Family] {
			if _, ok := r.defs[t.Family][name]; ok {
				allowed[name] = true
			}
		}
	}
	t.Tools = slices.Clone(t.Tools)
	t.Servers = slices.Clone(t.Servers)
	t.SourceIDs = slices.Clone(t.SourceIDs)
	r.tasks[t.ID] = &execution{Task: t, allowed: allowed}
	return nil
}
func (r *Run) Start(taskID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.tasks[taskID]
	if e == nil || e.started {
		return reject("execution_context_required", "a queued task is required")
	}
	e.active, e.started = true, true
	return nil
}
func (r *Run) Finish(taskID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.tasks[taskID]; e != nil {
		e.active = false
	}
}
func (r *Run) TaskTools(taskID string) []Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Tool
	if e := r.tasks[taskID]; e != nil {
		for name := range e.allowed {
			out = append(out, r.defs[e.Family][name].Tool)
		}
	}
	return out
}

type Prepared struct {
	run          *Run
	taskID, name string
	args         contract.Object
	family       Family
}

func (r *Run) Prepare(taskID, name string, args contract.Object) (*Prepared, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.tasks[taskID]
	if e == nil || !e.active {
		return nil, reject("execution_context_required", "a running task is required")
	}
	if !e.allowed[name] {
		return nil, reject("tool_not_allowed", "tool is outside the registered task")
	}
	if e.Role == "planner" && (e.Family != Business || name != "insights_query_metrics" || e.directSent) {
		return nil, reject("planner_direct_scope", "Planner direct authorization is single-use")
	}
	args = maps.Clone(args)
	if args == nil {
		args = contract.Object{}
	}
	tool := r.defs[e.Family][name]
	if e.Family == Business {
		fillAssignedTime(e.Window, name, args, tool.InputSchema)
	}
	if err := tool.schema.Validate(args); err != nil {
		return nil, reject("schema_validation", err.Error())
	}
	if err := r.scope(e, name, args); err != nil {
		return nil, err
	}
	return &Prepared{r, taskID, name, args, e.Family}, nil
}

func (p *Prepared) Arguments() contract.Object { return maps.Clone(p.args) }
func (p *Prepared) Family() Family             { return p.family }
func (p *Prepared) Name() string               { return p.name }

// PeakSlots returns the maximum concurrent transport slots occupied during this run.
func (r *Run) PeakSlots() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peakSlots
}

// AcquireSlot reserves one transport concurrency slot until the returned
// release function is called.
func (r *Run) AcquireSlot(ctx context.Context) (func(), error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r.slots <- struct{}{}:
	}
	r.mu.Lock()
	r.activeSlots++
	if r.activeSlots > r.peakSlots {
		r.peakSlots = r.activeSlots
	}
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			r.activeSlots--
			r.mu.Unlock()
			<-r.slots
		})
	}, nil
}

// SendClaimed validates execution authority and sends on an already-acquired slot.
func (r *Run) SendClaimed(ctx context.Context, p *Prepared, started func(queryID string)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	check, err := r.claimPrepared(p)
	if err != nil {
		return nil, err
	}
	return r.transports[check.family].Call(ctx, check.name, check.args, started)
}

func (r *Run) Send(ctx context.Context, p *Prepared, started func(queryID string)) (json.RawMessage, error) {
	if p == nil || p.run != r {
		return nil, reject("execution_context_required", "call was not approved in this run")
	}
	release, err := r.AcquireSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return r.SendClaimed(ctx, p, started)
}

// UseLocalResult applies the same execution authorization as Send without
// taking a transport slot. The evidence owner verifies query equivalence.
func (r *Run) UseLocalResult(ctx context.Context, p *Prepared) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := r.claimPrepared(p)
	return err
}

func (r *Run) claimPrepared(p *Prepared) (*Prepared, error) {
	if p == nil || p.run != r {
		return nil, reject("execution_context_required", "call was not approved in this run")
	}
	check, err := r.Prepare(p.taskID, p.name, p.args)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.tasks[p.taskID]
	if !e.active || (e.Role == "planner" && e.directSent) {
		return nil, reject("execution_context_required", "task ended or direct authorization was consumed")
	}
	if e.Role == "planner" {
		e.directSent = true
	}
	return check, nil
}

func (r *Run) RecordNative(taskID, sourceID, name string, args contract.Object, raw json.RawMessage) {
	var reply contract.Object
	if contract.Decode(raw, &reply) != nil || reply["isError"] == true {
		return
	}
	data := contract.Map(contract.Map(reply["structuredContent"])["data"])
	if data == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.tasks[taskID]
	if e == nil || e.Family != Native || !e.started || !e.allowed[name] {
		return
	}
	ids := map[string][]int64{}
	for kind, tag := range map[string]string{"pod": "pod", "node": "pod_node", "cluster": "pod_cluster"} {
		if id, ok := contract.Int(contract.Map(data[kind])["id"]); ok && id > 0 {
			ids[kind] = append(ids[kind], id)
		}
		if name == "insights_meta_tag_values" && contract.String(contract.Map(args["body"])["tag_name"]) == tag {
			for _, item := range contract.List(data["list"]) {
				if id, ok := contract.Int(contract.Map(item)["value"]); ok && id > 0 {
					ids[kind] = append(ids[kind], id)
				}
			}
		}
	}
	if len(ids) != 0 {
		r.proof[sourceID] = ids
		e.SourceIDs = append(e.SourceIDs, sourceID)
	}
}
func HasTool(tools []string, name string) bool { return slices.Contains(tools, name) }
func IsError(raw json.RawMessage) bool {
	var flag struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(raw, &flag) != nil || flag.IsError
}
func isSafeName(s string) bool { return s != "" && strings.TrimSpace(s) == s }
