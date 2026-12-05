package replay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/web"
)

type webScript struct {
	model   *scripted
	start   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *webScript) Complete(ctx context.Context, tier llm.Tier, request llm.Request) (llm.Response, error) {
	if request.Purpose == "intent" {
		if strings.Contains(request.Messages[1].Content, "停止验证") {
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		}
		w.once.Do(func() { close(w.start) })
		select {
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		case <-w.release:
		}
	}
	return w.model.Complete(ctx, tier, request)
}

func TestRecordedWebLifecycle(t *testing.T) {
	ref := os.Getenv("RCAGENT_PYTHON_REFERENCE")
	if ref == "" {
		t.Skip("set RCAGENT_PYTHON_REFERENCE for recorded web smoke")
	}
	dir, err := caseDirectory(filepath.Join(ref, "var", "offline-data", "cases"), "prd56-peak-followup")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := decodeFile(dir, "case.json", &f); err != nil {
		t.Fatal(err)
	}
	var input contract.Input
	if err := decodeFile(dir, f.Turns[0].Input, &input); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	recorded := &fixtureServer{dir: dir}
	recorded.active.Store(&f.Turns[0])
	sourceHTTP := httptest.NewServer(recorded)
	defer sourceHTTP.Close()
	workspace := t.TempDir()
	conf, err := config.From(func(key string) string {
		switch key {
		case "RCAGENT_MCP_PROFILE":
			return "business"
		case "RCAGENT_BUSINESS_MCP_URL":
			return sourceHTTP.URL + "/mcp"
		case "RCAGENT_WORKSPACE_ROOT":
			return workspace
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	model := &scripted{id: f.ID, turn: f.Turns[0], client: contract.String(input["target_resource"])}
	gate := &webScript{model: model, start: make(chan struct{}), release: make(chan struct{})}
	service, err := engine.New(ctx, conf, engine.Options{Model: gate})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	listener := httptest.NewUnstartedServer(nil)
	origin := "http://" + listener.Listener.Addr().String()
	server, err := web.New(service, origin)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	listener.Config.Handler = server
	listener.Start()
	defer listener.Close()
	client := listener.Client()
	client.Timeout = 4 * time.Second
	send := func(method, path string, payload any, status int) []byte {
		t.Helper()
		var body io.Reader
		if payload != nil {
			raw, _ := contract.JSON(payload)
			body = strings.NewReader(string(raw))
		}
		req, err := http.NewRequest(method, origin+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", origin)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s %s: %d %s (%v)", method, path, resp.StatusCode, string(data), err)
		}
		return data
	}
	view := func(method, path string, payload any, status int) contract.Object {
		t.Helper()
		var value contract.Object
		if err := contract.Decode(send(method, path, payload, status), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if html := string(send("GET", "/", nil, 200)); !strings.Contains(html, "RCAgent") || !strings.Contains(html, "/api/") {
		t.Fatal("missing embedded client")
	}
	if v := view("GET", "/api/health", nil, 200); v["ready"] != true {
		t.Fatal(v)
	}
	submit := contract.Object{"question": input.Question(), "target_resource": input["target_resource"], "query_window": input["query_window"]}
	first := view("POST", "/api/runs", submit, 202)
	incident, run := contract.String(first["incident_id"]), contract.String(first["run_id"])
	<-gate.start
	active := view("GET", "/api/runs/"+run, nil, 200)
	if active["finished"] != false || len(contract.List(active["progress"])) == 0 {
		t.Fatal(active)
	}
	view("POST", "/api/runs", contract.Object{"question": "同时提交新问题", "incident_id": incident}, 409)
	close(gate.release)
	poll := func(id string) contract.Object {
		t.Helper()
		end := time.Now().Add(8 * time.Second)
		for time.Now().Before(end) {
			item := view("GET", "/api/runs/"+id, nil, 200)
			if item["finished"] == true {
				return item
			}
			time.Sleep(22 * time.Millisecond)
		}
		t.Fatal("run did not finish")
		return nil
	}
	first = poll(run)
	sources := contract.List(first["sources"])
	if len(sources) == 0 || len(contract.List(first["evidence_cards"])) == 0 {
		t.Fatal(first)
	}
	sid := contract.String(contract.Map(sources[0])["id"])
	path := "/api/runs/" + run + "/sources/" + sid
	preview := view("GET", path, nil, 200)
	chart := contract.Map(preview["chart"])
	if chart["metric"] != latency || len(contract.List(chart["points"])) != 61 || preview["truncated"] != false {
		t.Fatal(preview)
	}
	var next contract.Input
	if err := decodeFile(dir, f.Turns[1].Input, &next); err != nil {
		t.Fatal(err)
	}
	model.turn = f.Turns[1]
	recorded.active.Store(&f.Turns[1])
	follow := view("POST", "/api/runs", contract.Object{"question": next.Question(), "incident_id": incident}, 202)
	run2 := contract.String(follow["run_id"])
	follow = poll(run2)
	calls, _ := contract.Int(follow["business_calls"])
	if calls != 0 || !strings.Contains(contract.String(follow["body"]), "13297.3") {
		t.Fatal(follow)
	}
	view("GET", "/api/runs/"+run2+"/sources/"+sid, nil, 200)
	detail := view("GET", "/api/incidents/"+incident, nil, 200)
	if len(contract.List(detail["turns"])) != 2 {
		t.Fatal(detail)
	}
	var listing []contract.Object
	if err := contract.Decode(send("GET", "/api/incidents", nil, 200), &listing); err != nil || len(listing) != 1 {
		t.Fatalf("incidents %v %v", listing, err)
	}
	view("POST", "/api/runs/"+run2+"/cancel", contract.Object{}, 409)
	stop := view("POST", "/api/runs", contract.Object{"question": "停止验证", "query_window": input["query_window"]}, 202)
	run3 := contract.String(stop["run_id"])
	view("POST", "/api/runs/"+run3+"/cancel", contract.Object{}, 200)
	if stopped := poll(run3); stopped["status"] != "interrupted" {
		t.Fatal(stopped)
	}
	view("POST", "/api/runs", contract.Object{"question": strings.Repeat("x", 128<<10)}, 413)
	request, _ := http.NewRequest("POST", origin+"/api/runs", strings.NewReader("{}"))
	request.Header.Set("Origin", "http://localhost:9999")
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatal(fmt.Sprintf("external origin got %d", response.StatusCode))
	}
}
