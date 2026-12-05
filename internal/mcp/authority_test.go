package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type fixture struct {
	tools []Tool
	sent  atomic.Int32
}

func (f *fixture) Open(context.Context) ([]Tool, error) { return f.tools, nil }
func (f *fixture) Close(context.Context) error          { return nil }
func (f *fixture) Call(_ context.Context, _ string, _ contract.Object, started func(string)) (json.RawMessage, error) {
	if started != nil {
		started(contract.ID("qry"))
	}
	f.sent.Add(1)
	return json.RawMessage(`{"isError":false,"structuredContent":{"data":{"pod":{"id":7}}}}`), nil
}
func TestAuthorityRejectsBeforeRemoteSend(t *testing.T) {
	ctx := context.Background()
	schema := json.RawMessage(`{"type":"object"}`)
	native := &fixture{tools: []Tool{{Name: "insights_k8s_resource", InputSchema: schema}, {Name: "insights_query_list", InputSchema: schema},
		{Name: "insights_meta_tag_values", InputSchema: schema}, {Name: "unsafe_other_method", InputSchema: schema}}}
	business := &fixture{tools: []Tool{{Name: "insights_metric_history", InputSchema: schema}}}
	window := contract.Window{Start: 1000, End: 2000}
	r := NewRun("integrated", window, []string{"*"}, map[Family]Transport{Native: native, Business: business}, nil)
	if err := r.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ReadTools(Native)) != 14 || len(ReadTools(Business)) != 14 {
		t.Fatal("wrong white list size")
	}
	if _, err := r.Prepare("missing", "insights_k8s_resource", nil); err == nil {
		t.Fatal("unregistered task accepted")
	}
	task := Task{ID: "task", Role: "worker", Family: Native, Window: window, Tools: []string{"insights_k8s_resource", "insights_query_list"}}
	if err := r.Register(task); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(task.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		args contract.Object
		code string
	}{
		{"insights_query_list", contract.Object{"body": contract.Object{"database": "flow", "table": "apps", "time_start": 999, "time_end": 2000}}, "scope_change_required"},
		{"insights_k8s_resource", contract.Object{"query": contract.Object{"pod_id": 7}}, "identity_evidence_required"},
		{"unsafe_other_method", nil, "tool_not_allowed"},
	} {
		_, err := r.Prepare(task.ID, c.name, c.args)
		var rejected *Rejection
		if !errors.As(err, &rejected) || rejected.Code != c.code {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if native.sent.Load() != 0 || business.sent.Load() != 0 {
		t.Fatal("rejected calls went outbound")
	}
	receipt := json.RawMessage(`{"structuredContent":{"data":{"list":[{"value":7}]}},"isError":false}`)
	args := contract.Object{"body": contract.Object{"tag_name": "pod"}}
	r.RecordNative(task.ID, "source_native", "insights_meta_tag_values", args, receipt)
	approved, err := r.Prepare(task.ID, "insights_k8s_resource", contract.Object{"query": contract.Object{"pod_id": 7}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Send(ctx, approved, nil); err != nil || native.sent.Load() != 1 {
		t.Fatalf("approved call %v", err)
	}
}
