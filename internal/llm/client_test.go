package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
)

func fixtureClient(server *httptest.Server) *Client {
	return NewClient(config.Model{Name: "scripted", BaseURL: server.URL}, time.Second, 3*time.Second)
}
func reply(w http.ResponseWriter, text string, finish bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q,\"reasoning_content\":\"private\"}}]}\n\n", text)
	if finish {
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"prompt_tokens_details\":{\"cached_tokens\":13}}}\n\ndata: [DONE]\n\n")
	}
}
func TestFrozenToolsAndDraftPrefix(t *testing.T) {
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		requests <- b
		reply(w, "结论", true)
	}))
	defer server.Close()
	router := NewRouter(fixtureClient(server), fixtureClient(server), 1, 1)
	tools := []Tool{{Type: "function", Function: Definition{Name: "search_materials", Parameters: json.RawMessage(`{"type":"object"}`)}},
		{Type: "function", Function: Definition{Name: "close_investigation", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	stack := NewStack("固定规则", "原题", tools)
	res, err := router.Complete(context.Background(), Fast, stack.Request("plan", "当前材料为空", true))
	if err != nil || res.Usage.CacheReadTokens != 13 || !res.Usage.CacheReported {
		t.Fatalf("%+v %v", res, err)
	}
	if err = stack.Append(res, nil); err != nil {
		t.Fatal(err)
	}
	_, err = router.Complete(context.Background(), Fast, stack.Request("draft", "最新证据", false))
	if err != nil {
		t.Fatal(err)
	}
	a, b := <-requests, <-requests
	var first, last struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
		Choice   string            `json:"tool_choice"`
	}
	json.Unmarshal(a, &first)
	json.Unmarshal(b, &last)
	if last.Choice != "none" || !bytes.Equal(first.Tools, last.Tools) || !bytes.Equal(first.Messages[0], last.Messages[0]) ||
		!bytes.Equal(first.Messages[1], last.Messages[1]) || strings.Contains(string(b), "当前材料为空") {
		t.Fatalf("unstable prefix or persisted progress: %s / %s", a, b)
	}
}
func TestRateLimitLetsAnotherRequestUseSlot(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", 429)
			return
		}
		reply(w, "ok", true)
	}))
	defer server.Close()
	router := NewRouter(fixtureClient(server), fixtureClient(server), 1, 1)
	backoff := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := router.Complete(context.Background(), Fast, Request{Event: func(kind string, _ map[string]any) {
			if kind == "model_transport_retry" {
				close(backoff)
			}
		}})
		done <- err
	}()
	select {
	case <-backoff:
	case <-time.After(3 * time.Second):
		t.Fatal("retry was not scheduled")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	if _, err := router.Complete(ctx, Fast, Request{}); err != nil {
		t.Fatal("other call could not get the single slot", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected three requests, got %d", hits.Load())
	}
}
func TestStreamRetainsPartialAndNoneFallback(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Request
		json.NewDecoder(r.Body).Decode(&req)
		if calls.Add(1) == 1 {
			if req.ToolChoice != "none" {
				t.Error("expected tool_choice none")
			}
			http.Error(w, "unsupported tool_choice none", 400)
			return
		}
		if len(req.Tools) != 0 || req.ToolChoice != "" {
			t.Error("expected fallback without tools")
		}
		reply(w, "已收到的半段", false)
	}))
	defer server.Close()
	router := NewRouter(fixtureClient(server), fixtureClient(server), 1, 1)
	var fellBack bool
	out, err := router.Complete(context.Background(), Strong, Request{ToolChoice: "none",
		Tools: []Tool{{Type: "function", Function: Definition{Name: "read_material", Parameters: json.RawMessage(`{}`)}}},
		Event: func(kind string, _ map[string]any) {
			if kind == "tool_choice_none_fallback" {
				fellBack = true
			}
		}})
	if err == nil || out.Text != "已收到的半段" || !fellBack || calls.Load() != 2 {
		t.Fatalf("%+v %v fallback=%v calls=%v", out, err, fellBack, calls.Load())
	}
}

func TestStreamMergesRepeatedLabelsAndSplitToolArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_77","function":{"name":"read_material","arguments":"{\"label\":\""}},{"index":1,"id":"call_","function":{"name":"search_","arguments":"{"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_77","function":{"name":"read_material","arguments":"x"}},{"index":1,"id":"88","function":{"name":"materials","arguments":"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_","function":{"name":"read_","arguments":"x"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":25,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":11}}}`,
			"[DONE]",
		} {
			fmt.Fprintf(w, "data: %s\n\n", frame)
		}
	}))
	defer server.Close()
	out, err := fixtureClient(server).Send(context.Background(), Request{})
	if err != nil || len(out.Calls) != 2 || out.Calls[0].ID != "call_77" || out.Calls[0].Function != (Function{"read_material", `{"label":"xx"}`}) ||
		out.Calls[1].ID != "call_88" || out.Calls[1].Function != (Function{"search_materials", `{}`}) || out.Usage.CacheReadTokens != 11 {
		t.Fatalf("stream reply: %+v %v", out, err)
	}
}
