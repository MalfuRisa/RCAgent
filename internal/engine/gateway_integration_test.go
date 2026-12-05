package engine

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

func TestGatewayNativeTrip(t *testing.T) {
	endpoint := os.Getenv("RCAGENT_INTEGRATION_MCP")
	if endpoint == "" {
		t.Skip("started by the gateway integration test")
	}
	token := os.Getenv("RCAGENT_INTEGRATION_TOKEN")
	var samples map[string]contract.Object
	if err := contract.Decode([]byte(os.Getenv("RCAGENT_INTEGRATION_NATIVE_ARGS")), &samples); err != nil {
		t.Fatal(err)
	}
	window := contract.Window{Start: 1793059200, End: 1793060100}
	if t.Run("interop", func(t *testing.T) {
		testGatewayNativeTools(t, endpoint, token, samples, window)
	}) {
		t.Run("budget", func(t *testing.T) {
			testGatewayNativeBudget(t, endpoint, token, samples["insights_query_metric"], window)
		})
	}
}

func testGatewayNativeTools(t *testing.T, endpoint, token string, samples map[string]contract.Object, window contract.Window) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	unauth := mcp.NewClient(endpoint, "", time.Second, time.Second)
	defer unauth.Close(context.Background())
	if _, err := unauth.Open(ctx); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("unauthenticated Open: %v", err)
	}
	client := mcp.NewClient(endpoint, token, time.Second, 3*time.Second)
	run := mcp.NewRun("native", window, []string{"*"}, map[mcp.Family]mcp.Transport{mcp.Native: client}, nil)
	defer run.Close(context.Background())
	if err := run.Open(ctx); err != nil {
		t.Fatal(err)
	}
	names := mcp.ReadTools(mcp.Native)
	if definitions := run.Definitions(mcp.Native); len(definitions) != len(names) || len(names) != 14 {
		t.Fatalf("compiled native tools=%v", definitions)
	}
	for _, name := range names {
		args, ok := samples[name]
		if !ok {
			t.Fatalf("missing gateway example for %s", name)
		}
		err := run.Register(mcp.Task{ID: name, Family: mcp.Native, Role: "worker", Window: window, Tools: []string{name}})
		if err != nil {
			t.Fatal(err)
		}
		if err = run.Start(name); err != nil {
			t.Fatal(err)
		}
		prepared, err := run.Prepare(name, name, args)
		if err != nil {
			t.Fatalf("validate %s: %v", name, err)
		}
		callCtx, closeCall := context.WithTimeout(ctx, 1800*time.Millisecond)
		var queryID string
		raw, err := run.Send(callCtx, prepared, func(id string) { queryID = id })
		closeCall()
		run.Finish(name)
		var reply contract.Object
		if err != nil || contract.Decode(raw, &reply) != nil || reply["isError"] == true || contract.Map(reply["structuredContent"]) == nil || queryID == "" {
			t.Fatalf("%s structured reply=%s error=%v", name, raw, err)
		}
		t.Logf("compiled and invoked %s query_id=%s", name, queryID)
	}
}

func testGatewayNativeBudget(t *testing.T, endpoint, token string, args contract.Object, window contract.Window) {
	t.Helper()
	var draftAt time.Time
	model := scriptedModel(func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
		switch req.Purpose {
		case "intent":
			return textResponse(intent.Card{Kind: intent.Open, Client: "client", Granularity: "window"}), nil
		case "planner":
			assignment := contract.Object{"question": "查询已限定的指标", "tools": []string{"insights_query_metric"}}
			return llm.Response{Calls: []llm.Call{toolCall("dispatch", "dispatch_native", assignment)}}, nil
		case "worker":
			return llm.Response{Calls: []llm.Call{toolCall("metric", "insights_query_metric", args)}}, nil
		case "draft":
			draftAt = time.Now()
			return textResponse("取证时间已用完。"), nil
		default:
			return llm.Response{}, fmt.Errorf("unexpected model purpose %s", req.Purpose)
		}
	})
	cfg, err := config.From(func(key string) string {
		switch key {
		case "RCAGENT_NATIVE_MCP_URL":
			return endpoint
		case "RCAGENT_NATIVE_MCP_TOKEN":
			return token
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workspace = t.TempDir()
	svc, err := New(context.Background(), cfg, Options{Model: model, Total: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	input := contract.Input{"incident_text": "查 client 指标。", "target_resource": "client", "query_window": window}
	// Input windows enter the engine as decoded JSON dictionaries.
	raw, err := contract.JSON(input)
	if err != nil || contract.Decode(raw, &input) != nil {
		t.Fatal("invalid test input")
	}
	admission, err := svc.Admit(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := svc.Execute(context.Background(), admission, input, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	draftDelay := draftAt.Sub(admission.Received)
	if draftDelay < 1900*time.Millisecond || draftDelay > 2200*time.Millisecond {
		t.Fatalf("draft started after %s", draftDelay)
	}
	sources := delivery.Report.Sources
	if len(sources) != 1 || sources[0].Status != "cancelled_by_budget" {
		t.Fatalf("cancelled tool archive: %+v", sources)
	}
	t.Logf("agent_start_unix_nano=%d draft_after=%s archive_status=%s", admission.Received.UnixNano(), draftDelay, sources[0].Status)
}
