package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// Stack keeps the frozen role prefix and complete call/receipt groups.
// Progress is added only to the detached Request.
type Stack struct {
	prefix []Message
	tools  []Tool
	groups [][]Message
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
	for _, group := range s.groups {
		for _, message := range group {
			message.Calls = append([]Call(nil), message.Calls...)
			messages = append(messages, message)
		}
	}
	if progress != "" {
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
	s.groups = append(s.groups, append([]Message{first}, replies...))
	return nil
}

func (s *Stack) Follow(text string) {
	s.groups = append(s.groups, []Message{{Role: "user", Content: text}})
}

func (s *Stack) NeedsCompaction(capacity, reserve int, last Usage) bool {
	if capacity <= 0 || len(s.groups) < 2 {
		return false
	}
	req := s.Request("", "", true)
	data, _ := contract.JSON([]any{req.Messages, req.Tools})
	return max(len(data)/3, int(last.InputTokens))+reserve >= capacity*85/100
}

// Compact replaces only completed older exchanges. Original tool receipts
// stay in the archive. If summarization fails, source cards replace only tool
// contents that can still be retrieved by source ID.
func (s *Stack) Compact(ctx context.Context, model Model) (compacted bool, mode string) {
	if len(s.groups) < 2 {
		return false, "none"
	}
	cut := len(s.groups) - 1
	data, _ := contract.JSON(s.groups[:cut])
	req := Request{Purpose: "compaction", Messages: []Message{
		{Role: "system", Content: "压缩已结算消息。保留有效要求、更正、已证实原值和 source_id、缺口；摘要本身不能作原证。"},
		{Role: "user", Content: string(data)},
	}}
	answer, err := model.Complete(ctx, Fast, req)
	if err == nil && len(answer.Calls) == 0 && strings.TrimSpace(answer.Text) != "" && len(answer.Text) < len(data) {
		s.groups = append([][]Message{{{Role: "user", Content: "旧轮摘要，可按来源回读原文：\n" + answer.Text}}}, s.groups[cut:]...)
		return true, "summary"
	}
	mode = "none"
	for _, group := range s.groups[:cut] {
		for i, message := range group {
			if message.Role != "tool" {
				continue
			}
			var raw contract.Object
			if contract.Decode([]byte(message.Content), &raw) != nil {
				continue
			}
			if structured := contract.Map(raw["structuredContent"]); structured != nil {
				raw = structured
			}
			id := contract.String(raw["source_id"])
			if id == "" {
				continue
			}
			card, _ := contract.JSON(contract.Object{"source_id": id, "status": raw["status"], "notice": "原文已归档，使用 read_material 读取。"})
			if len(card) < len(message.Content) {
				group[i].Content = string(card)
				compacted, mode = true, "source_card_fallback"
			}
		}
	}
	return compacted, mode
}
