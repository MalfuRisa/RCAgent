package replay

import (
	"encoding/json"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

func TestReplayPlannerClosesOnlyWhenEnginePermits(t *testing.T) {
	fixture := &fixtureServer{}
	turn := &turnFixture{Receipts: []recording{
		{Family: "business", Tool: "insights_metric_history", Arguments: contract.Object{"server": "frontend"}},
		{Family: "business", Tool: "insights_metric_history", Arguments: contract.Object{"server": "operator"}},
		{Family: "business", Tool: "insights_metric_history", Arguments: contract.Object{"server": "another-path"}},
	}}
	fixture.active.Store(turn)
	for _, r := range turn.Receipts[:2] {
		fixture.served.Store(recordedQuery{turn, r.Tool, replayQueryKey(r.Tool, r.Arguments)}, true)
	}
	model := recordedModel{fixtures: fixture}
	progress := llm.Message{Role: "user", Content: `{"can_close":true,"known_servers":["frontend","operator","another-path"]}`}
	req := llm.Request{Purpose: "planner", Messages: []llm.Message{progress},
		Tools: []llm.Tool{{Type: "function", Function: llm.Definition{Name: "dispatch_business", Parameters: json.RawMessage(`{"type":"object"}`)}}}}
	for range 2 {
		if _, ready := model.queryContext(req); ready {
			t.Fatal("replay closed immediately with an available recorded path")
		}
	}
	if _, ready := model.queryContext(req); !ready {
		t.Fatal("recorded evidence stopped changing but planner did not close")
	}
	req.Messages[0].Content = `{"can_close":false,"known_servers":["frontend","operator","another-path"]}`
	if _, ready := model.queryContext(req); ready {
		t.Fatal("replay bypassed the engine's required checks")
	}
}
