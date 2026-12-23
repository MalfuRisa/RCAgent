package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func loadRecordedCurvePair(t *testing.T) (*archive.Archive, archive.Source, archive.Source, intent.Card) {
	t.Helper()
	base := filepath.Join("..", "testdata")
	rawFront, err := os.ReadFile(filepath.Join(base, "frontend.json"))
	if err != nil {
		t.Fatal(err)
	}
	rawOper, err := os.ReadFile(filepath.Join(base, "operator.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, err := archive.Open(t.TempDir(), archive.Event{}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Journal.Close() })

	w := contract.Window{Start: 1795479360, End: 1795482960}
	ctx := contract.Object{"mcp_url": "http://recorded", "configured_backend": "kylin"}
	srcFront, err := a.Store(archive.Meta{
		Family: "business", Tool: "insights_metric_history", Status: "ok", QueryID: "q_front", Context: ctx,
		Arguments: contract.Object{"client": "test-client", "server": "frontend", "datasetId": "app-path",
			"metrics": []any{"server_response_time", "percentile95", "percentile99", "request_rate"}, "time": w},
	}, rawFront)
	if err != nil {
		t.Fatal(err)
	}
	srcOper, err := a.Store(archive.Meta{
		Family: "business", Tool: "insights_metric_history", Status: "ok", QueryID: "q_oper", Context: ctx,
		Arguments: contract.Object{"client": "test-client", "server": "operator", "datasetId": "app-path",
			"metrics": []any{"server_response_time", "percentile95", "request_rate"}, "time": w},
	}, rawOper)
	if err != nil {
		t.Fatal(err)
	}
	card := intent.Card{
		Kind: intent.Temporal, Client: "test-client",
		Servers: []string{"frontend", "operator"},
		Metrics: []string{"server_response_time"}, Dataset: "app-path", Granularity: "minute",
		WindowAction: "inherit", ResolvedWindow: w,
		RequiredChecks: []string{"peak_and_adjacent", "same_minute_direction"}, Anchor: "peak", AnchorServer: "frontend",
		FocusServer: "operator",
	}
	return a, srcFront, srcOper, card
}

func TestCompactionReconcilesFactsIncrementalAppendAndDoubleCompaction(t *testing.T) {
	a, srcFront, srcOper, card := loadRecordedCurvePair(t)
	cfg := config.Config{
		Fast:          config.Model{Name: "fast"},
		Strong:        config.Model{Name: "strong"},
		ContextTokens: 4000,
		OutputReserve: 256,
		ReadChars:     16000,
	}

	for _, useSummary := range []bool{false, true} {
		name := "program_source_cards_only"
		if useSummary {
			name = "llm_summary_sanitized_and_reconciled"
		}
		t.Run(name, func(t *testing.T) {
			summaryCalls := 0
			model := scriptedModel(func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
				if req.Purpose == "compaction" {
					summaryCalls++
					// Intentionally emit a faulty summary: omits frontend 09:00 and misattributes operator 141,084 µs to 09:01.
					return textResponse("已取得两条分钟曲线。frontend 在 09:01 达峰，时延为 96,859.4 µs。operator 在 09:01 为 141,084 µs。"), nil
				}
				return textResponse("ok"), nil
			})

			r := &investigation{
				service:  &Service{Config: cfg, model: model},
				archive:  a,
				evidence: context.Background(),
				mcp:      mcp.NewRun("business", card.ResolvedWindow, []string{"*"}, nil, nil),
				card:     card,
				scope:    memory.Scope{Resource: card.Client, Window: card.ResolvedWindow},
				cache:    map[string]archive.Source{},
			}
			r.updateEvidence()
			if len(r.result.Cards) < 4 {
				t.Fatalf("expected >=4 evidence cards, got %+v", r.result.Cards)
			}

			stack := llm.NewStack(plannerRules, "调查 frontend 与 operator 峰值对比", plannerTools())
			stack.SetReconciler(r.newRoleReconciler("planner", TaskSpec{}))

			// Populate bulky earlier groups so compaction triggers cleanly.
			call1 := toolCall("c1", "read_material", contract.Object{"source_id": srcFront.ID, "pointer": ""})
			reply1 := receipt(call1, contract.Object{"source_id": srcFront.ID, "pointer": "", "preview": strings.Repeat("BULKY_EXCERPT_1 ", 220), "read_entry": contract.Object{"source_id": srcFront.ID, "pointer": ""}})
			if err := stack.Append(llm.Response{Text: strings.Repeat("讨论1 ", 120), Calls: []llm.Call{call1}}, []llm.Message{reply1}); err != nil {
				t.Fatal(err)
			}
			call2 := toolCall("c2", "read_material", contract.Object{"source_id": srcOper.ID, "pointer": ""})
			reply2 := receipt(call2, contract.Object{"source_id": srcOper.ID, "pointer": "", "preview": strings.Repeat("BULKY_EXCERPT_2 ", 220), "read_entry": contract.Object{"source_id": srcOper.ID, "pointer": ""}})
			if err := stack.Append(llm.Response{Text: strings.Repeat("讨论2 ", 120), Calls: []llm.Call{call2}}, []llm.Message{reply2}); err != nil {
				t.Fatal(err)
			}
			// Add a small recent group (H10).
			callRecent := toolCall("c_recent", "search_materials", contract.Object{"query": "frontend"})
			if err := stack.Append(llm.Response{Calls: []llm.Call{callRecent}}, []llm.Message{receipt(callRecent, contract.Object{"results": []any{}})}); err != nil {
				t.Fatal(err)
			}

			if !useSummary {
				// Capacity large enough for source_cards + consolidated fact table.
				r.service.Config.ContextTokens = 6000
				local := stack.LocalProjectionWithFacts(a.CanRead)
				size, _ := r.evidenceRequestSize(llm.Fast, local.Request("planner", "", true))
				r.service.Config.ContextTokens = size.EstimatedTotalTokens*100/85 + 200
			} else {
				// Tight capacity forces LLM summary path.
				r.service.Config.ContextTokens = 1600
			}

			r.compactEvidence(r.evidence, llm.Fast, stack, "planner", `{"stage":"plan"}`, "")
			if !useSummary && summaryCalls != 0 {
				t.Fatalf("expected 0 summary calls in source_cards mode, got %d", summaryCalls)
			}
			if useSummary && summaryCalls != 1 {
				t.Fatalf("expected 1 summary call, got %d", summaryCalls)
			}

			// Verify Round 11 after 1st compaction contains all 4 latency facts,
			// alignment at 09:01, and zero faulty summary assertions.
			req11 := stack.Request("planner", r.progressWithStack(stack), true)
			wire11, _ := contract.JSON(req11.Messages)
			sWire11 := string(wire11)
			for _, want := range []string{"13297.3", "96859.4", "141084", "139096", "09:01", srcFront.ID, srcOper.ID, "/structuredContent/data/charts/0/series/0/points/44/1", "/structuredContent/data/charts/0/series/0/points/45/1"} {
				if !strings.Contains(sWire11, want) {
					t.Fatalf("round 11 missing %q in wire:\n%s", want, sWire11)
				}
			}
			if useSummary && strings.Contains(sWire11, "operator 在 09:01 为 141,084") {
				t.Fatalf("faulty numeric assertion survived in summary card:\n%s", sWire11)
			}
			// Progress must NOT duplicate already-visible latency facts in verified_facts_delta.
			prog11 := req11.Messages[len(req11.Messages)-1].Content
			if strings.Contains(prog11, "verified_facts_delta") {
				t.Fatalf("round 11 progress repeated already-visible facts: %s", prog11)
			}

			// Round 11 reads 09:00 request_rate (index 44, charts/3) -> E3 enters T11.
			budget := archive.NewReadBudget(16000)
			rm11Args := contract.Object{"source_id": srcFront.ID, "pointer": "/structuredContent/data/charts/3/series/0/points", "offset": 44, "limit": 1}
			rm11Res, ok := r.local("read_material", rm11Args, budget)
			if !ok || rm11Res["error"] != nil {
				t.Fatalf("read_material 44 failed: %+v", rm11Res)
			}
			a11 := toolCall("rm11", "read_material", rm11Args)
			if err := stack.Append(llm.Response{Calls: []llm.Call{a11}}, []llm.Message{receipt(a11, rm11Res)}); err != nil {
				t.Fatal(err)
			}

			// Round 12 wire request: prefix up to H10 MUST remain byte-identical!
			req12 := stack.Request("planner", r.progressWithStack(stack), true)
			for i := 0; i < len(req11.Messages)-1; i++ {
				b1, _ := contract.JSON(req11.Messages[i])
				b2, _ := contract.JSON(req12.Messages[i])
				if string(b1) != string(b2) {
					t.Fatalf("round 12 mutated prefix message %d:\nbefore=%s\nafter=%s", i, b1, b2)
				}
			}
			prog12 := req12.Messages[len(req12.Messages)-1].Content
			if strings.Contains(prog12, "verified_facts_delta") {
				t.Fatalf("round 12 progress repeated E3 or E1/E2: %s", prog12)
			}

			// Round 12 reads 09:01 request_rate (index 45, charts/3) -> E4 enters T12.
			rm12Args := contract.Object{"source_id": srcFront.ID, "pointer": "/structuredContent/data/charts/3/series/0/points", "offset": 45, "limit": 1}
			rm12Res, ok := r.local("read_material", rm12Args, budget)
			if !ok || rm12Res["error"] != nil {
				t.Fatalf("read_material 45 failed: %+v", rm12Res)
			}
			a12 := toolCall("rm12", "read_material", rm12Args)
			if err := stack.Append(llm.Response{Calls: []llm.Call{a12}}, []llm.Message{receipt(a12, rm12Res)}); err != nil {
				t.Fatal(err)
			}

			// Round 13 wire request: prefix up to T11 MUST remain byte-identical!
			req13 := stack.Request("planner", r.progressWithStack(stack), true)
			for i := 0; i < len(req12.Messages)-1; i++ {
				b1, _ := contract.JSON(req12.Messages[i])
				b2, _ := contract.JSON(req13.Messages[i])
				if string(b1) != string(b2) {
					t.Fatalf("round 13 mutated prefix message %d", i)
				}
			}

			// Append one bulky discussion/excerpt group and a small trailing turn so 2nd compaction
			// has real bulk to reclaim (trimming excerpt under source_cards, or folding T11/T12 under summary).
			c3 := toolCall("c3", "read_material", contract.Object{"source_id": srcFront.ID, "pointer": ""})
			reply3 := receipt(c3, contract.Object{"source_id": srcFront.ID, "pointer": "", "preview": strings.Repeat("BULKY_EXCERPT_3 ", 220), "read_entry": contract.Object{"source_id": srcFront.ID, "pointer": ""}})
			if err := stack.Append(llm.Response{Text: strings.Repeat("讨论3 ", 120), Calls: []llm.Call{c3}}, []llm.Message{reply3}); err != nil {
				t.Fatal(err)
			}
			cTail := toolCall("c_tail", "search_materials", contract.Object{"query": "tail"})
			if err := stack.Append(llm.Response{Calls: []llm.Call{cTail}}, []llm.Message{receipt(cTail, contract.Object{"results": []any{}})}); err != nil {
				t.Fatal(err)
			}

			// Second compaction: forces T11/T12 to be compacted and E1..E4 consolidated into ONE table.
			if !useSummary {
				r.service.Config.ContextTokens = 6000
				local2 := stack.LocalProjectionWithFacts(a.CanRead)
				size2, _ := r.evidenceRequestSize(llm.Fast, local2.Request("planner", "", true))
				r.service.Config.ContextTokens = size2.EstimatedTotalTokens*100/85 + 200
			} else {
				r.service.Config.ContextTokens = 900
				// Use a process-only summary for 2nd compaction.
				r.service.model = scriptedModel(func(_ context.Context, _ llm.Tier, req llm.Request) (llm.Response, error) {
					if req.Purpose == "compaction" {
						summaryCalls++
						return textResponse("已取得两路径时延及 frontend 请求速率样本。"), nil
					}
					return textResponse("ok"), nil
				})
			}
			r.compactEvidence(r.evidence, llm.Fast, stack, "planner", `{"stage":"plan"}`, "")
			if !useSummary && summaryCalls != 0 {
				t.Fatalf("expected 0 summary calls after 2nd compaction in source_cards mode, got %d", summaryCalls)
			}
			if useSummary && summaryCalls != 2 {
				t.Fatalf("expected 2 summary calls after 2nd compaction, got %d", summaryCalls)
			}
			reqAfter2 := stack.Request("planner", r.progressWithStack(stack), true)
			var tables []contract.Object
			for _, msg := range reqAfter2.Messages {
				var card contract.Object
				if contract.Decode([]byte(msg.Content), &card) != nil {
					continue
				}
				if card["kind"] == "旧轮摘要，仅供导航" {
					card = contract.Map(card["verified_facts"])
				}
				if card["kind"] == "程序核实事实表" {
					tables = append(tables, card)
				}
			}
			if len(tables) != 1 {
				t.Fatalf("got %d fact tables", len(tables))
			}
			wireAfter2, _ := contract.JSON(tables[0]["verified_facts"])
			sAfter2 := string(wireAfter2)
			for _, want := range []string{
				"13297.3", "96859.4", "141084", "139096",
				"6.68333", "0.233333",
				"/structuredContent/data/charts/3/series/0/points/44/1",
				"/structuredContent/data/charts/3/series/0/points/45/1",
			} {
				if !strings.Contains(sAfter2, want) {
					t.Fatalf("2nd compaction missing %q:\n%s", want, sAfter2)
				}
			}

		})
	}
}

func (r *investigation) progressWithStack(stack *llm.Stack) string {
	r.stack = stack
	return r.progress()
}

func TestIdenticalValuesAtDifferentTimestampsStayDistinct(t *testing.T) {
	w := contract.Window{Start: 10080, End: 10140}
	a, err := archive.Open(t.TempDir(), archive.Event{}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Journal.Close() })
	filters := []any{
		contract.Object{"field": "auto_service_0", "op": "eq", "values": []any{"client"}},
		contract.Object{"field": "auto_service_1", "op": "eq", "values": []any{"frontend"}},
	}
	raw, _ := contract.JSON(contract.Object{
		"isError": false,
		"structuredContent": contract.Object{"data": contract.Object{
			"time": w,
			"queryMeta": contract.Object{
				"requested":   contract.Object{"datasetId": "app-path", "filters": filters, "time": w},
				"constructed": contract.Object{"appliedFilters": filters, "requests": []any{contract.Object{"source": contract.Object{"database": "m", "table": "t"}, "interval": 60, "dataSource": "1m", "groupBy": []string{"toi"}}}},
			},
			"charts": []any{contract.Object{"metricKey": "server_response_time", "unit": "µs", "series": []any{contract.Object{
				"points": []any{[]any{10080000, 100}, []any{10140000, 100}},
			}}}},
		}},
	})
	src, err := a.Store(archive.Meta{
		Family: "business", Tool: "insights_metric_history", Status: "ok", QueryID: "q1",
		Context:   contract.Object{"mcp_url": "http://recorded", "configured_backend": "kylin"},
		Arguments: contract.Object{"client": "client", "server": "frontend", "datasetId": "app-path", "metrics": []any{"server_response_time"}, "time": w},
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	r := &investigation{archive: a, card: intent.Card{Kind: intent.Temporal, Client: "client", Servers: []string{"frontend"}, Metrics: []string{"server_response_time"}, ResolvedWindow: w}}
	series := archive.HistorySeries(src)
	for _, pt := range series[0].In(w) {
		r.addReadFact(series[0], pt)
	}
	view := r.newRoleReconciler("planner", TaskSpec{}).Consolidate()
	if len(view.FactIDs) != 2 {
		t.Fatalf("expected 2 distinct FactIDs for equal values at different timestamps, got %d: %v", len(view.FactIDs), view.FactIDs)
	}
	_ = json.Valid(nil)
}
