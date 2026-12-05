// Package llm owns streaming model requests and role conversations.
package llm

import (
	"context"
	"encoding/json"
)

type Tier string

const (
	Fast   Tier = "fast"
	Strong Tier = "strong"
)

type Tool struct {
	Type     string     `json:"type"`
	Function Definition `json:"function"`
}
type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}
type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type Call struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Message struct {
	Role       string `json:"role"`
	Content    string `json:"content,omitempty"`
	Calls      []Call `json:"tool_calls,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
}
type Request struct {
	Model         string                                 `json:"model"`
	Messages      []Message                              `json:"messages"`
	Tools         []Tool                                 `json:"tools,omitempty"`
	ToolChoice    string                                 `json:"tool_choice,omitempty"`
	Stream        bool                                   `json:"stream"`
	StreamOptions map[string]bool                        `json:"stream_options,omitempty"`
	Purpose       string                                 `json:"-"`
	JSONOnly      bool                                   `json:"-"`
	Event         func(kind string, data map[string]any) `json:"-"`
}
type Usage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	Reported        bool  `json:"reported"`
	CacheReported   bool  `json:"cache_reported"`
}
type Response struct {
	Text     string
	Calls    []Call
	Reason   string
	Usage    Usage
	Thinking string
}
type Model interface {
	Complete(context.Context, Tier, Request) (Response, error)
}
type Sender interface {
	Send(context.Context, Request) (Response, error)
}
