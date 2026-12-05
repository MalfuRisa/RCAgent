package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type failingSummary struct{}

func (failingSummary) Complete(context.Context, Tier, Request) (Response, error) {
	return Response{}, errors.New("fixture summary unavailable")
}

func TestCompactionReportsActualSourceCardFallback(t *testing.T) {
	ctx := context.Background()
	stack := NewStack("规则", "任务", nil)
	call := Call{ID: "call_1", Function: Function{Name: "search_materials", Arguments: "{}"}}
	original := `{"source_id":"source_test","status":"ok","preview":"` + strings.Repeat("归档原文", 120) + `"}`
	if err := stack.Append(Response{Calls: []Call{call}}, []Message{{Role: "tool", ToolCallID: call.ID, Content: original}}); err != nil {
		t.Fatal(err)
	}
	stack.Follow("保留最新一轮")
	if compacted, mode := stack.Compact(ctx, failingSummary{}); !compacted || mode != "source_card_fallback" {
		t.Fatalf("compacted=%t mode=%q", compacted, mode)
	}
	messages := stack.Request("plan", "", true).Messages
	if len(messages) != 5 || messages[2].Calls[0].ID != call.ID || messages[3].ToolCallID != call.ID ||
		len(messages[3].Content) >= len(original) || !strings.Contains(messages[3].Content, "source_test") || messages[4].Content != "保留最新一轮" {
		t.Fatalf("invalid fallback stack: %+v", messages)
	}
	if compacted, mode := stack.Compact(ctx, failingSummary{}); compacted || mode != "none" {
		t.Fatalf("an unchanged card was reported as compacted: %t %q", compacted, mode)
	}
}
