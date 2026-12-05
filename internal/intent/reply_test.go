package intent

import (
	"context"
	"slices"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

type cardModel string

func (m cardModel) Complete(context.Context, llm.Tier, llm.Request) (llm.Response, error) {
	return llm.Response{Text: string(m)}, nil
}

func TestResolveKeepsComparisonInStructuredCheckReply(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	input := contract.Input{"task": "查 client 到 frontend 与 operator 的普通响应时延和方向",
		"query_window": contract.Object{"start": 60, "end": 3660}}
	model := cardModel(`{
		"kind":"temporal_comparison","client":"client","servers":["frontend","operator"],
		"metrics":["server_response_time"],"dataset":"metrics","granularity":"minute","window_action":"replace",
		"required_checks":[{"check":"peak_and_adjacent","anchor":"peak","anchor_server":"operator"},
			{"check":"peak_and_adjacent","anchor":"peak","anchor_server":"frontend"},
			{"check":"same_minute_direction","anchor":"peak","anchor_server":"frontend","focus_server":"operator"},"shape"]
	}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, d)
	if err != nil || card.Client != "client" || card.Dataset != "app-path" || card.Anchor != "peak" || card.AnchorServer != "frontend" || card.FocusServer != "operator" ||
		!slices.Equal(card.RequiredChecks, []string{"peak_and_adjacent", "same_minute_direction", "shape"}) {
		t.Fatalf("decoded card %+v: %v", card, err)
	}
}

func TestResolveUsesPeakAsMinuteWhenQuestionAsksWhenItPeaked(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	input := contract.Input{"task": "查 client 到 frontend 的峰值是哪一分钟",
		"query_window": contract.Object{"start": 60, "end": 3660}}
	model := cardModel(`{"kind":"direct_metrics","client":"client","servers":["frontend"],"metrics":["server_response_time"],
		"granularity":"minute","window_action":"replace","required_checks":["peak","minute"]}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, d)
	if err != nil || card.Kind != Temporal || card.Anchor != "peak" {
		t.Fatalf("peak intent %+v: %v", card, err)
	}
}
