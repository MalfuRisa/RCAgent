package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// Stack keeps the frozen role prefix and complete call/receipt groups.
// Progress is added only to the detached Request.
type Stack struct {
	prefix          []Message
	tools           []Tool
	groups          [][]Message
	view            [][]Message
	progressSources SourceLookup
}

func NewStack(system, task string, tools []Tool) *Stack {
	s := &Stack{prefix: []Message{{Role: "system", Content: system}, {Role: "user", Content: task}}, tools: copyTools(tools)}
	sort.Slice(s.tools, func(a, b int) bool { return s.tools[a].Function.Name < s.tools[b].Function.Name })
	return s
}

func copyTools(tools []Tool) []Tool {
	out := append([]Tool(nil), tools...)
	for i := range out {
		out[i].Function.Parameters = append(json.RawMessage(nil), out[i].Function.Parameters...)
	}
	return out
}

func (s *Stack) Request(purpose, progress string, toolsEnabled bool) Request {
	messages := append([]Message(nil), s.prefix...)
	for _, group := range s.view {
		for _, message := range group {
			message.Calls = append([]Call(nil), message.Calls...)
			messages = append(messages, message)
		}
	}
	if progress != "" {
		if s.progressSources != nil {
			progress = trimProgress(progress, s.progressSources)
		}
		messages = append(messages, Message{Role: "user", Content: progress})
	}
	choice := ""
	if !toolsEnabled && len(s.tools) != 0 {
		choice = "none"
	}
	return Request{Messages: messages, Tools: copyTools(s.tools), ToolChoice: choice, Purpose: purpose}
}

func (s *Stack) Append(result Response, replies []Message) error {
	if len(result.Calls) != len(replies) {
		return errors.New("incomplete assistant/tool exchange")
	}
	for i, reply := range replies {
		if reply.Role != "tool" || reply.ToolCallID != result.Calls[i].ID {
			return errors.New("tool reply does not match its assistant call")
		}
	}
	first := Message{Role: "assistant", Content: result.Text, Calls: append([]Call(nil), result.Calls...)}
	s.appendGroup(append([]Message{first}, replies...))
	return nil
}

func (s *Stack) Follow(text string) {
	s.appendGroup([]Message{{Role: "user", Content: text}})
}

func (s *Stack) appendGroup(group []Message) {
	s.groups = append(s.groups, group)
	s.view = append(s.view, group)
}

func (s *Stack) NeedsCompaction(capacity, reserve int, last Usage) bool {
	if capacity <= 0 || !s.HasHistory() {
		return false
	}
	req := s.Request("", "", true)
	data, _ := contract.JSON([]any{req.Messages, req.Tools})
	return max(len(data)/3, int(last.InputTokens))+reserve >= capacity*85/100
}

func (s *Stack) HasHistory() bool { return len(s.view) != 0 }

// Compact compares the next wire request at each step. The original groups
// remain available while the effective view only gets smaller.
func (s *Stack) Compact(ctx context.Context, model Model, readable SourceLookup, capacity int, measure func(*Stack) (RequestSize, error)) (bool, string) {
	if capacity <= 0 || !s.HasHistory() || ctx.Err() != nil {
		return false, "none"
	}
	before, err := measure(s)
	if err != nil {
		return false, "none"
	}
	local := s.LocalProjection(readable)
	mode := "none"
	if size, err := measure(&local); err == nil && size.SmallerThan(before) {
		*s, before, mode = local, size, "source_cards"
	}
	if before.EstimatedTotalTokens < capacity*85/100 {
		return mode != "none", mode
	}
	summaryCtx, cancel, ok := SummaryContext(ctx)
	if !ok {
		return mode != "none", mode
	}
	defer cancel()
	projection, ok := s.SummaryProjection(summaryCtx, model, readable, true)
	if ok {
		if size, err := measure(&projection); err == nil && size.SmallerThan(before) && ctx.Err() == nil {
			*s = projection
			return true, "summary"
		}
	}
	return mode != "none", mode
}
