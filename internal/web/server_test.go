package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func TestRetryLostSubmissionResponse(t *testing.T) {
	ctx := context.Background()
	db, err := memory.Open(ctx, filepath.Join(t.TempDir(), "test.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &engine.Service{Memory: db, Owner: "local"}
	const origin = "http://127.0.0.1:8765"
	srv, err := New(svc, origin)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	call := func(method, path, body string, want int) contract.Object {
		t.Helper()
		req := httptest.NewRequest(method, origin+"/api/"+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		srv.ServeHTTP(out, req)
		var got contract.Object
		if err := contract.Decode(out.Body.Bytes(), &got); err != nil || out.Code != want {
			t.Fatalf("%s %s: HTTP %d, want %d, body %s", method, path, out.Code, want, out.Body)
		}
		return got
	}

	// The browser lost the first response, so it knows neither incident_id nor run_id.
	const msg = "29767410-f0f4-4213-a346-53055d7d73ad"
	const payload = `{"question":"latency","incident_id":null,"message_id":"` + msg + `","target_resource":"frontend"}`
	ad, err := svc.Admit(ctx, contract.Input{"incident_text": "latency", "message_id": msg, "target_resource": "frontend"})
	if err != nil || !ad.New {
		t.Fatalf("initial admission: %v", err)
	}
	srv.jobs[ad.RunID] = &job{runID: ad.RunID, incident: ad.IncidentID, question: "latency", cancel: func() {}, progress: []string{"fetching"}}
	got := call("POST", "runs", payload, 202)
	if got["run_id"] != ad.RunID || got["incident_id"] != ad.IncidentID || got["finished"] != false || got["progress"].([]any)[0] != "fetching" {
		t.Fatalf("retry did not resume the live job: %v", got)
	}
	call("POST", "runs", strings.Replace(payload, "frontend", "operator", 1), 409)
	call("POST", "runs", `{"question":"latency","incident_id":"`+ad.IncidentID+`","message_id":"other"}`, 409)
	delete(srv.jobs, ad.RunID)
	if got := call("GET", "runs/"+ad.RunID, "", 200); got["finished"] != false {
		t.Fatalf("valid lease reported as interrupted: %v", got)
	}
	delivery, _ := contract.JSON(engine.Delivery{Report: engine.Report{ExecutionStatus: "completed", Body: "original answer"}})
	if ok, err := db.Deliver(ctx, ad.Turn, delivery, []byte("{}"), nil); err != nil || !ok {
		t.Fatalf("deliver: %t, %v", ok, err)
	}
	got = call("POST", "runs", payload, 202)
	if got["run_id"] != ad.RunID || got["body"] != "original answer" || got["finished"] != true {
		t.Fatalf("retry did not return the original result: %v", got)
	}
	history := call("GET", "incidents/"+ad.IncidentID, "", 200)["turns"].([]any)
	if len(history) != 1 || history[0].(map[string]any)["message_id"] != msg {
		t.Fatalf("unexpected history: %v", history)
	}

	// Same text submitted deliberately as a follow-up gets a separate run.
	next, err := svc.Admit(ctx, contract.Input{"incident_text": "latency", "target_resource": "frontend", "incident_id": ad.IncidentID, "message_id": "other"})
	if err != nil || !next.New || next.Seq != 2 || next.RunID == ad.RunID {
		t.Fatalf("new message: %+v, %v", next, err)
	}
	followup := `{"question":"latency","incident_id":"` + ad.IncidentID + `","message_id":"other","target_resource":"frontend"}`
	if got := call("POST", "runs", followup, 202); got["run_id"] != next.RunID || got["finished"] != false {
		t.Fatalf("follow-up retry: %v", got)
	}
	if err := db.Interrupt(ctx, next.Turn); err != nil {
		t.Fatal(err)
	}
	if got := call("POST", "runs", followup, 202); got["status"] != "interrupted" || got["finished"] != true {
		t.Fatalf("interrupted retry: %v", got)
	}
}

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
