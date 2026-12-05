package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestModernStatelessNegotiationAndCancellation(t *testing.T) {
	for _, wanted := range []string{"budget_investigation", "user_cancelled"} {
		t.Run(wanted, func(t *testing.T) {
			type observed struct {
				id         any
				query      string
				parameters contract.Object
			}
			called, noticed := make(chan observed, 1), make(chan observed, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request contract.Object
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				method := contract.String(request["method"])
				if method != "initialize" && (r.Header.Get("Mcp-Method") != method || r.Header.Get("Mcp-Protocol-Version") != "2026-07-28" || r.Header.Get("Mcp-Session-Id") != "") {
					t.Errorf("invalid modern headers for %s", method)
				}
				write := func(result any) {
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(contract.Object{"jsonrpc": "2.0", "id": request["id"], "result": result})
				}
				switch method {
				case "initialize":
					write(contract.Object{"protocolVersion": "2026-07-28"})
				case "tools/list":
					write(contract.Object{"tools": []any{}})
				case "tools/call":
					if r.Header.Get("Mcp-Name") != "insights_list_databases" {
						t.Error("call did not identify the MCP tool")
					}
					called <- observed{id: request["id"], query: r.Header.Get("X-Query-Id")}
					<-r.Context().Done()
				case "notifications/cancelled":
					if r.Header.Get("Mcp-Name") != "" || r.Header.Get("X-Request-Timeout-Ms") != "" {
						t.Error("notification inherited tool headers")
					}
					noticed <- observed{query: r.Header.Get("X-Query-Id"), parameters: contract.Map(request["params"])}
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected %s", method)
					w.WriteHeader(400)
				}
			}))
			defer srv.Close()
			client := NewClient(srv.URL, "", time.Second, time.Second)
			defer client.Close(context.Background())
			if _, err := client.Open(context.Background()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			if wanted == "budget_investigation" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
			}
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := client.Call(ctx, "insights_list_databases", contract.Object{}, nil)
				done <- err
			}()
			var first observed
			select {
			case first = <-called:
			case <-time.After(time.Second):
				t.Fatal("tool request was not sent")
			}
			if wanted == "user_cancelled" {
				cancel()
			}
			if err := <-done; !errors.Is(err, ctx.Err()) {
				t.Fatal(err)
			}
			select {
			case n := <-noticed:
				if n.query == "" || n.query != first.query || n.parameters["requestId"] != first.id || n.parameters["reason"] != wanted {
					t.Fatalf("notification %+v, request %+v", n, first)
				}
			case <-time.After(time.Second):
				t.Fatal("cancellation notification missing")
			}
		})
	}
}
