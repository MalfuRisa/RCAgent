package archive

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func newArchive(t *testing.T) *Archive {
	t.Helper()
	a, err := Open(t.TempDir(), Event{}, NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Journal.Close(); err != nil {
			t.Error(err)
		}
	})
	return a
}

func TestConcurrentStorePublishesOnlyDurableSources(t *testing.T) {
	a := newArchive(t)
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			for _, meta := range a.Index() {
				data, err := os.ReadFile(meta.RawPath)
				if err != nil || Hash(data) != meta.Hash {
					t.Errorf("visible source was not installed: %v", err)
					return
				}
			}
			select {
			case <-done:
				return
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}()
	var writers sync.WaitGroup
	for i := 0; i < 48; i++ {
		writers.Add(1)
		go func(index int) {
			defer writers.Done()
			s, err := a.Store(Meta{Tool: "sample", Arguments: contract.Object{"i": index}}, json.RawMessage(fmt.Sprintf("{\"n\":%d}", index)))
			if err != nil {
				t.Error(err)
				return
			}
			s.Arguments["i"] = -1
			s.Raw[0] = '['
			got, ok := a.Get(s.ID)
			if !ok || Hash(got.Raw) != got.Hash || got.Arguments["i"] == -1 {
				t.Error("copy changed registered source")
			}
		}(i)
	}
	writers.Wait()
	close(done)
	wg.Wait()
	entries, err := os.ReadDir(filepath.Join(a.Root, "sources"))
	if err != nil || len(entries) != 48 {
		t.Fatalf("files %d %v", len(entries), err)
	}
	for _, entry := range entries {
		if !ValidSourceID(strings.TrimSuffix(entry.Name(), ".json")) {
			t.Fatalf("leftover %q", entry.Name())
		}
	}
}

func TestPointerPaginationAndSharedBudget(t *testing.T) {
	a := newArchive(t)
	source, err := a.Store(Meta{Tool: "sample"}, []byte("{\"z\":[\"abcdefghijklmnopqrstuvwxyz\",3,{\"~b/a\":\"中𐐷文!\"}],\"a\":4}"))
	if err != nil {
		t.Fatal(err)
	}
	req := ReadRequest{SourceID: source.ID, Pointer: "/z", Limit: 2, MaxChars: 10}
	first, err := a.Read(req)
	if err != nil {
		t.Fatal(err)
	}
	expected := contract.Object{"oversized_item": true, "read_entry": contract.Object{"source_id": source.ID, "pointer": "/z/0",
		"offset": 0, "limit": 10, "max_chars": 10}, "preview": "\"abcdefghi", "preview_is_fragment": true}
	if first["next_offset"] != 1 || !reflect.DeepEqual(first["items_or_text"], []contract.Object{expected}) {
		t.Fatalf("first %+v", first)
	}
	req.Pointer, req.Offset, req.MaxChars = "/z/2/~0b~1a", 1, 10
	page, err := a.Read(req)
	if err != nil || page["items_or_text"] != "𐐷文" || page["next_offset"] != 3 {
		t.Fatalf("unicode %+v %v", page, err)
	}
	size := visibleChars(func() contract.Object {
		ret := contract.Object{}
		for k, v := range page {
			ret[k] = v
		}
		ret["visible_budget"] = contract.Object{"limit": 450, "used": 0, "remaining": 450, "calls": 1, "truncated": 0}
		return ret
	}())
	budget := NewReadBudget(450)
	if b := budget.Apply(req, page); b["items_or_text"] == nil || budget.used != size {
		t.Fatalf("first read %+v used %d, expected %d", b, budget.used, size)
	}
	second := budget.Apply(req, page)
	if second["items_or_text"] != nil || second["truncated"] != true || budget.truncated != 1 || budget.calls != 2 {
		t.Fatalf("shared budget %+v", second)
	}
}

func TestRecordedBusinessEvidence(t *testing.T) {
	ref := os.Getenv("RCAGENT_PYTHON_REFERENCE")
	if ref == "" {
		t.Skip("set RCAGENT_PYTHON_REFERENCE for recorded evidence")
	}
	dir := filepath.Join(ref, "var", "offline-data", "cases", "prd50-open")
	data, err := os.ReadFile(filepath.Join(dir, "case.json"))
	if err != nil {
		t.Fatal(err)
	}
	var testCase struct {
		Turns []struct {
			Receipts []struct {
				ID        string `json:"source_id"`
				Tool      string
				Status    string
				Family    string
				Arguments contract.Object
				Response  string
			}
		}
	}
	if err := contract.Decode(data, &testCase); err != nil {
		t.Fatal(err)
	}
	series, panels := 0, 0
	for _, item := range testCase.Turns[0].Receipts {
		if item.Tool != "insights_metric_history" && item.Tool != "insights_query_metrics" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, item.Response))
		if err != nil {
			t.Fatal(err)
		}
		source := Source{Meta: Meta{ID: item.ID, Tool: item.Tool, Status: item.Status, Family: item.Family,
			Arguments: item.Arguments, Context: contract.Object{"mcp_url": "recorded"}}, Raw: raw}
		if StageFact(source) == nil {
			t.Fatalf("missing handoff for %s", item.Tool)
		}
		for _, metric := range HistorySeries(source) {
			series++
			points := metric.In(metric.Window)
			if len(points) == 0 {
				t.Fatal("no finite points")
			}
			value, err := Pointer(raw, points[0].Pointer+"/1")
			if err != nil || string(value) != fmt.Sprint(points[0].Value) {
				t.Fatalf("point %s %v", value, err)
			}
		}
		cards := WindowMetrics(source, window(item.Arguments["time"]), Path{Client: "k8s-10-44-56-107"})
		for _, card := range cards {
			panels++
			value, err := Pointer(raw, card.Pointer)
			if err != nil || string(value) != fmt.Sprint(card.Value) {
				t.Fatalf("metric %s %v", value, err)
			}
		}
	}
	if series == 0 || panels == 0 {
		t.Fatalf("verified %d curves and %d window cards", series, panels)
	}
}
