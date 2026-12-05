package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestStreamableHTTPPagingAndSession(t *testing.T) {
	var notifications atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("missing authorization")
		}
		if r.Method == http.MethodDelete {
			if r.Header.Get("Mcp-Session-Id") != "fixture-session" {
				t.Error("missing close session")
			}
			w.WriteHeader(204)
			return
		}
		var request struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if request.Method != "initialize" && (r.Header.Get("Mcp-Session-Id") != "fixture-session" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18") {
			t.Error("session headers absent")
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "fixture-session")
			result = map[string]string{"protocolVersion": "2025-06-18"}
		case "notifications/initialized":
			notifications.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			page := map[string]any{"tools": []Tool{{Name: "insights_status", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
			if request.Params["cursor"] == nil {
				page["nextCursor"] = "page2"
			} else {
				page["tools"] = []Tool{{Name: "insights_catalog", InputSchema: json.RawMessage(`{"type":"object"}`)}}
			}
			result = page
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"isError\":true}}\n\n", request.ID)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer server.Close()
	client := NewClient(server.URL, "fixture-key", time.Second, 2*time.Second)
	ctx := context.Background()
	tools, err := client.Open(ctx)
	if err != nil || len(tools) != 2 || tools[1].Name != "insights_catalog" {
		t.Fatalf("%v %v", tools, err)
	}
	reply, err := client.Call(ctx, "insights_status", contract.Object{}, nil)
	if err != nil || !IsError(reply) {
		t.Fatalf("%s %v", reply, err)
	}
	if err = client.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if notifications.Load() != 1 {
		t.Fatal("initialize notification missing")
	}
}
