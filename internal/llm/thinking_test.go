package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
)

func TestThinkingOptionsOnWire(t *testing.T) {
	for _, test := range []struct {
		mode, role, effective string
		expected              map[string]any
	}{
		{"", "intent", "", map[string]any{}},
		{"off", "worker", "off", map[string]any{"enable_thinking": false}},
		{"on", "draft", "on", map[string]any{"enable_thinking": true}},
		{"low", "planner", "low", map[string]any{"enable_thinking": true, "reasoning_effort": "low"}},
		{"medium", "planner", "medium", map[string]any{"enable_thinking": true, "reasoning_effort": "medium"}},
		{"high", "planner", "high", map[string]any{"enable_thinking": true, "reasoning_effort": "high"}},
		{"high", "intent", "off", map[string]any{"enable_thinking": false, "response_format": map[string]any{"type": "json_object"}}},
	} {
		t.Run(test.mode+"_"+test.role, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				got := map[string]any{}
				for _, field := range []string{"enable_thinking", "reasoning_effort", "response_format"} {
					if val, ok := payload[field]; ok {
						got[field] = val
					}
				}
				if !reflect.DeepEqual(got, test.expected) {
					t.Errorf("options=%+v, expected %+v", got, test.expected)
				}
				replyThinkingTest(w)
			}))
			defer srv.Close()
			client := NewClient(config.Model{Name: "fixture", BaseURL: srv.URL, Thinking: test.mode}, time.Second, time.Second)
			out, err := client.Send(context.Background(), Request{Purpose: test.role, JSONOnly: test.role == "intent"})
			if err != nil || out.Thinking != test.effective || out.Text != "{}" || !out.Usage.Reported {
				t.Fatalf("response=%+v err=%v", out, err)
			}
		})
	}
}

func TestThinkingSurvivesUnsupportedJSONModeFallback(t *testing.T) {
	requests := make(chan map[string]any, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		requests <- payload
		if payload["response_format"] != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"error":{"message":"response_format is not supported"}}`)
			return
		}
		replyThinkingTest(w)
	}))
	defer srv.Close()
	client := NewClient(config.Model{Name: "fixture", BaseURL: srv.URL, Thinking: "off"}, time.Second, time.Second)
	router := NewRouter(client, client, 1, 1)
	out, err := router.Complete(context.Background(), Fast, Request{Purpose: "intent", JSONOnly: true})
	if err != nil || out.Thinking != "off" || len(requests) != 2 {
		t.Fatalf("response=%+v err=%v attempts=%d", out, err, len(requests))
	}
	first, second := <-requests, <-requests
	if first["response_format"] == nil || second["response_format"] != nil || first["enable_thinking"] != false || second["enable_thinking"] != false {
		t.Fatalf("initial=%+v fallback=%+v", first, second)
	}
}

func replyThinkingTest(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintln(w, `data: {"choices":[{"index":0,"finish_reason":"stop","delta":{"content":"{}","reasoning_content":"private content"}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
	fmt.Fprintln(w)
	fmt.Fprint(w, "data: [DONE]\n\n")
}
