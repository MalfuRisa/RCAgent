package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func TestSourcePreviewTruncatesWithoutSplittingCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.json")
	text := strings.Repeat("微", previewLimit+1)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	preview, truncated, err := readPreview(path)
	if err != nil || !truncated || !utf8.ValidString(preview) || utf8.RuneCountInString(preview) != previewLimit {
		t.Fatalf("truncated=%t, characters=%d, error=%v", truncated, utf8.RuneCountInString(preview), err)
	}
}

func TestPreviewReadsDatabaseOnlySourceWithoutExportFile(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	conf, err := config.From(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	conf.Workspace = ws
	svc, err := engine.New(ctx, conf, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	ad, err := svc.Admit(ctx, contract.Input{"incident_text": "check", "query_window": contract.Object{"start": 60, "end": 180}})
	if err != nil {
		t.Fatal(err)
	}
	archDir := filepath.Join(ws, "runs", ad.RunID)
	a, err := archive.Open(archDir, archive.Event{RunID: ad.RunID}, archive.NewRedactor(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Journal.Close()

	raw := json.RawMessage(`{"isError":false,"structuredContent":{"data":{"charts":[{"metricKey":"server_response_time","unit":"µs","series":[{"points":[[60000,12.5]]}]}]}}}`)
	prep, err := a.Prepare(archive.Meta{StorageVersion: memory.SourceStorageVersion, Family: "business", Tool: "insights_metric_history", Status: "ok"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Memory.CommitSource(ctx, ad.Turn, memory.SourceRecord{Meta: prep.Meta, Raw: prep.Raw}); err != nil {
		t.Fatal(err)
	}
	deliveryBytes, _ := contract.JSON(engine.Delivery{
		Root: archDir, RunID: ad.RunID, IncidentID: ad.IncidentID, MessageID: ad.MessageID, ExecutionStatus: "completed",
		Report: engine.Report{RunID: ad.RunID, IncidentID: ad.IncidentID, ExecutionStatus: "completed", AnswerStatus: "completed", Body: "ok", Sources: []archive.Meta{prep.Meta}},
	})
	memBytes, _ := contract.JSON(memory.Saved{Archive: archDir, Refs: []memory.Reference{{ID: prep.ID, Meta: prep.Meta, Hash: prep.Hash}}})
	if ok, err := svc.Memory.Deliver(ctx, ad.Turn, deliveryBytes, memBytes, nil); err != nil || !ok {
		t.Fatalf("deliver = %v, %v", ok, err)
	}

	srv, err := New(svc, "http://127.0.0.1:8765")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/runs/"+ad.RunID+"/sources/"+prep.ID, nil)
	req.Host = "127.0.0.1:8765"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload contract.Object
	if err = contract.Decode(rec.Body.Bytes(), &payload); err != nil || contract.Map(payload["chart"]) == nil {
		t.Fatalf("preview payload = %s, err = %v", rec.Body.String(), err)
	}
}
