package replay

import (
	"maps"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestRecordedToolsAndEquivalentChartFormat(t *testing.T) {
	args := contract.Object{"datasetId": "app-path", "server": "frontend", "client": "client", "chartFormat": "text",
		"metrics": []any{"server_response_time"}, "time": contract.Object{"start": 1, "end": 3601}}
	turn := turnFixture{Receipts: []recording{{Family: "business", Tool: "insights_metric_history", Arguments: args}}}
	f := fixtureServer{}
	f.active.Store(&turn)
	tools := recordedTools(&turn)
	if len(tools) != 1 || tools[0].Name != "insights_metric_history" {
		t.Fatalf("discovered tools = %v", tools)
	}
	var schema contract.Object
	if contract.Decode(tools[0].InputSchema, &schema) != nil || schema["additionalProperties"] != false {
		t.Fatalf("recorded tool accepted unrelated parameters: %s", tools[0].InputSchema)
	}
	request := maps.Clone(args)
	delete(request, "chartFormat")
	if got := f.find("insights_metric_history", request); got == nil {
		t.Fatal("omitted rendering option rejected a recorded query")
	}
	request["server"] = "another-service"
	if got := f.find("insights_metric_history", request); got != nil {
		t.Fatal("matched an unrecorded service")
	}
	request["server"] = "frontend"
	request["time"] = contract.Object{"start": 2, "end": 3601}
	if got := f.find("insights_metric_history", request); got != nil {
		t.Fatal("matched an unrecorded time window")
	}
}
