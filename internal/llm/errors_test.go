package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
)

func TestInputOverflowClassification(t *testing.T) {
	const key = "test-provider-key"
	cases := []struct {
		name     string
		status   int
		wire     string
		code     string
		overflow bool
		partial  string
	}{
		{"http code", 400, `{"error":{"code":"context_length_exceeded","message":"rejected test-provider-key"}}`, "context_length_exceeded", true, ""},
		{"text compatibility", 400, "This model's maximum context length is 8192 tokens.", "", true, ""},
		{"generic 413", 413, "request entity too large", "", false, ""},
		{"different code", 400, `{"error":{"code":"invalid_file","message":"context length exceeded"}}`, "invalid_file", false, ""},
		{"sse failed proposal", 200, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\",\"tool_calls\":[{\"index\":0,\"id\":\"bad\",\"function\":{\"name\":\"query\",\"arguments\":\"{}\"}}]}}]}\n\n" +
			"event: error\ndata: {\"error\":{\"code\":\"context_window_exceeded\",\"message\":\"rejected test-provider-key\"}}\n\n", "context_window_exceeded", true, "partial"},
		{"sse top level", 200, "event: error\ndata: {\"code\":\"context_length_exceeded\",\"message\":\"prompt rejected\"}\n\n", "context_length_exceeded", true, ""},
		{"sse text compatibility", 200, "event: error\ndata: maximum context length is 8,192 tokens\n\n", "", true, ""},
		{"output length", 200, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n", "", false, "partial"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(c.status)
				_, _ = fmt.Fprint(w, c.wire)
			}))
			defer srv.Close()
			client := NewClient(config.Model{Name: "mock", BaseURL: srv.URL, APIKey: key}, time.Second, time.Second)
			result, err := client.Send(context.Background(), Request{})
			if err == nil || IsInputOverflow(err) != c.overflow || result.Text != c.partial || len(result.Calls) != 0 ||
				strings.Contains(err.Error(), key) {
				t.Fatalf("unexpected failure or partial response: %+v %v", result, err)
			}
			var httpErr *HTTPError
			var providerErr *ProviderError
			if errors.As(err, &httpErr) && httpErr.Code != c.code ||
				errors.As(err, &providerErr) && providerErr.Code != c.code {
				t.Fatalf("provider code missing: %+v / %+v", httpErr, providerErr)
			}
		})
	}
}
