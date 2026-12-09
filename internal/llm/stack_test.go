package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
)

type summaryModel func(context.Context, Tier, Request) (Response, error)

func (model summaryModel) Complete(ctx context.Context, tier Tier, request Request) (Response, error) {
	return model(ctx, tier, request)
}

func TestCompactionTriesSourceCardsBeforeStrongSummary(t *testing.T) {
	ctx := context.Background()
	stack := NewStack("规则", "任务", nil)
	call := Call{ID: "call_1", Function: Function{Name: "search_materials", Arguments: "{}"}}
	original := `{"source_id":"source_test","status":"ok","preview":"` + strings.Repeat("归档原文", 120) + `"}`
	settled := Response{Calls: []Call{call}, Text: strings.Repeat("早期讨论", 80)}
	if err := stack.Append(settled, []Message{{Role: "tool", ToolCallID: call.ID, Content: original}}); err != nil {
		t.Fatal(err)
	}
	stack.Follow("保留最新一轮")
	readable := func(id, pointer string) bool { return id == "source_test" && pointer == "" }
	measure := func(view *Stack) (RequestSize, error) {
		return EstimateRequest(config.Model{Name: "planner"}, view.Request("planner", `{"missing":["检查 B"]}`, true), 64)
	}
	before, _ := measure(stack)
	noSummary := summaryModel(func(context.Context, Tier, Request) (Response, error) {
		t.Fatal("source cards already fit the proactive budget")
		return Response{}, nil
	})
	if compacted, mode := stack.Compact(ctx, noSummary, readable, 1000, measure); !compacted || mode != "source_cards" {
		t.Fatalf("compacted=%t mode=%q", compacted, mode)
	}
	local, _ := measure(stack)
	if !local.SmallerThan(before) {
		t.Fatalf("source cards did not reduce the wire request: %v -> %v", before, local)
	}
	messages := stack.Request("plan", "", true).Messages
	if len(messages) != 5 || messages[2].Calls[0].ID != call.ID || messages[3].ToolCallID != call.ID ||
		len(messages[3].Content) >= len(original) || !strings.Contains(messages[3].Content, "source_test") || messages[4].Content != "保留最新一轮" {
		t.Fatalf("invalid source-card stack: %+v", messages)
	}
	if compacted, mode := stack.Compact(ctx, noSummary, readable, 1000, measure); compacted || mode != "none" {
		t.Fatalf("an unchanged card was reported as compacted: %t %q", compacted, mode)
	}
	model := summaryModel(func(_ context.Context, tier Tier, req Request) (Response, error) {
		if tier != Strong || req.Purpose != "compaction" || strings.Contains(req.Messages[1].Content, "归档原文") {
			t.Fatal("proactive summary must use Strong and the trimmed view")
		}
		return Response{Text: "讨论已结算。"}, nil
	})
	if compacted, mode := stack.Compact(ctx, model, readable, 200, measure); !compacted || mode != "summary" {
		t.Fatalf("compacted=%t mode=%q", compacted, mode)
	}
	after, _ := measure(stack)
	messages = stack.Request("planner", `{"missing":["检查 B"]}`, true).Messages
	if !after.SmallerThan(local) || len(messages) != 5 || !strings.Contains(messages[2].Content, "source_test") ||
		messages[3].Content != "保留最新一轮" || !strings.Contains(messages[4].Content, "检查 B") {
		t.Fatalf("invalid summary projection: %v -> %v, %+v", local, after, messages)
	}
	if stack.groups[0][1].Content != original {
		t.Fatal("compaction changed the original exchange")
	}
}
