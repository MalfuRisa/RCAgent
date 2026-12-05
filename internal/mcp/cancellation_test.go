package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type wireQuery struct {
	id     int64
	query  string
	limit  int
	header http.Header
}
type wireCancel struct {
	requestID int64
	reason    string
	header    http.Header
}

func TestToolQueryCancellation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		user   bool
		reason string
	}{
		{"evidence deadline", false, "budget_investigation"},
		{"user cancellation", true, "user_cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbound := make(chan wireQuery, 1)
			cancelled := make(chan wireCancel, 1)
			streamClosed := make(chan struct{})
			noticeClosed := make(chan struct{})
			stop := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var request struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
					Params struct {
						RequestID int64  `json:"requestId"`
						Reason    string `json:"reason"`
					} `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch request.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "cancel-test-session")
					_ = json.NewEncoder(w).Encode(contract.Object{"id": request.ID, "result": contract.Object{"protocolVersion": "2025-06-18"}})
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
				case "tools/list":
					_ = json.NewEncoder(w).Encode(contract.Object{"id": request.ID, "result": contract.Object{"tools": []Tool{}}})
				case "tools/call":
					limit, _ := strconv.Atoi(r.Header.Get("X-Request-Timeout-Ms"))
					outbound <- wireQuery{request.ID, r.Header.Get("X-Query-Id"), limit, r.Header.Clone()}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						close(streamClosed)
					case <-time.After(30 * time.Second):
						t.Error("tool request ran the full simulated query")
					case <-stop:
					}
				case "notifications/cancelled":
					if request.ID != 0 {
						t.Error("cancellation must be a JSON-RPC notification")
					}
					cancelled <- wireCancel{request.Params.RequestID, request.Params.Reason, r.Header.Clone()}
					select {
					case <-r.Context().Done():
						close(noticeClosed)
					case <-stop:
					}
				}
			}))
			defer srv.Close()
			defer close(stop)
			client := NewClient(srv.URL, "fixture-token", time.Second, 5*time.Second)
			if _, err := client.Open(context.Background()); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			start := time.Now()
			result := make(chan error, 1)
			started := make(chan string, 1)
			go func() {
				_, err := client.Call(ctx, "insights_metric_history", contract.Object{}, func(queryID string) { started <- queryID })
				result <- err
			}()
			var query wireQuery
			select {
			case query = <-outbound:
			case <-time.After(time.Second):
				t.Fatal("MCP did not receive tool request")
			}
			if query.limit < 1 || query.limit > 2000 || query.query == "" || query.query != <-started {
				t.Fatalf("tool request headers = %+v", query)
			}
			if tc.user {
				cancel()
			}
			want := context.DeadlineExceeded
			if tc.user {
				want = context.Canceled
			}
			select {
			case err := <-result:
				if !errors.Is(err, want) {
					t.Fatalf("query error = %v, want %v", err, want)
				}
				t.Logf("tool call released after %s", time.Since(start))
			case <-time.After(time.Until(start.Add(2200 * time.Millisecond))):
				t.Fatal("tool call held the slot past 2.2s")
			}
			select {
			case notice := <-cancelled:
				if notice.requestID != query.id || notice.reason != tc.reason {
					t.Fatalf("cancel notification = %+v, tool request ID = %d", notice, query.id)
				}
				for _, key := range []string{"Authorization", "MCP-Protocol-Version", "Mcp-Session-Id", "X-Query-Id"} {
					if query.header.Get(key) == "" || notice.header.Get(key) != query.header.Get(key) {
						t.Errorf("%s was not preserved", key)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("no MCP cancellation notification")
			}
			for _, done := range []<-chan struct{}{streamClosed, noticeClosed} {
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("original stream or notification connection remained open")
				}
			}
			if _, err := client.Call(ctx, "insights_metric_history", nil, func(string) { t.Error("started an already cancelled query") }); !errors.Is(err, want) {
				t.Fatalf("already cancelled return = %v", err)
			}
			if err := client.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQueryTimeoutCapsAdvertisedBudget(t *testing.T) {
	limits := make(chan int, 2)
	ids := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ ID int64 }
		_ = json.NewDecoder(r.Body).Decode(&request)
		timeout, _ := strconv.Atoi(r.Header.Get("X-Request-Timeout-Ms"))
		limits <- timeout
		ids <- r.Header.Get("X-Query-Id")
		_ = json.NewEncoder(w).Encode(contract.Object{"id": request.ID, "result": contract.Object{"isError": false}})
	}))
	defer server.Close()
	client := NewClient(server.URL, "", time.Second, 500*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 2 {
		if _, err := client.Call(ctx, "insights_status", nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := <-limits; got <= 0 || got > 500 {
			t.Fatalf("configured timeout was not the cap: %d", got)
		}
	}
	if first, second := <-ids, <-ids; first == "" || second == "" || first == second {
		t.Fatalf("query IDs %q, %q", first, second)
	}
}
