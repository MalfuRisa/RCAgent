package web

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
)

func TestHealthExposesBothConfiguredModels(t *testing.T) {
	service := &engine.Service{Config: config.Config{Fast: config.Model{Name: "fast-test"}, Strong: config.Model{Name: "strong-test"}}}
	const origin = "http://127.0.0.1:8765"
	server, err := New(service, origin)
	if err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	server.ServeHTTP(out, httptest.NewRequest(http.MethodGet, origin+"/api/health", nil))
	var payload contract.Object
	if err := contract.Decode(out.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if out.Code != http.StatusOK || payload["model"] != "fast-test" || payload["fast_model"] != "fast-test" || payload["strong_model"] != "strong-test" {
		t.Fatalf("health HTTP %d, payload %v", out.Code, payload)
	}
}
