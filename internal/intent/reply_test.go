package intent

import (
	"context"
	"slices"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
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

func TestResolveNormalizesAdjacentPeakAndExplicitClientScope(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	input := contract.Input{
		"incident_text":   "查该客户端到 api 的峰前一分钟、峰值和峰后一分钟。",
		"target_resource": "client-from-input",
		"query_window":    contract.Object{"start": 60, "end": 3660},
	}
	model := cardModel(`{"kind":"temporal_comparison","servers":["api"],"metrics":["server_response_time"],
		"required_checks":["minute_offset=-1","minute_offset=+1","shape"]}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, d)
	if err != nil || card.Client != "client-from-input" || card.MissingClarification != "" ||
		!slices.Equal(card.RequiredChecks, []string{"shape", "peak_and_adjacent"}) {
		t.Fatalf("scope and adjacent peak intent %+v: %v", card, err)
	}
}

func TestResolvePreservesExplicitComparisonWhoseModelOnlyRequestedCurve(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	input := contract.Input{
		"incident_text": "查 client 到 api 和 db 的峰前一分钟、峰值和峰后一分钟。api 达峰当分钟，另一条路径比上一分钟升了还是降了？短时尖峰还是持续高位？",
		"query_window":  contract.Object{"start": 60, "end": 3660},
	}
	model := cardModel(`{"kind":"temporal_comparison","client":"client","servers":["db","api"],
		"metrics":["server_response_time"],"required_checks":["curve"]}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, d)
	if err != nil || card.Anchor != "peak" || card.AnchorServer != "api" || card.FocusServer != "db" ||
		!slices.Equal(card.RequiredChecks, []string{"curve", "peak_and_adjacent", "shape", "same_minute_direction"}) {
		t.Fatalf("explicit comparison %+v: %v", card, err)
	}
}

func TestOpenIntentKeepsExplicitMetricsAndDiscardsNavigationHints(t *testing.T) {
	d, err := LoadDictionary()
	if err != nil {
		t.Fatal(err)
	}
	input := contract.Input{"incident_text": "排查 client 访问各服务的时延异常，也需要看 P95。",
		"query_window": contract.Object{"start": 60, "end": 3660}}
	model := cardModel(`{"kind":"open_investigation","client":"client",
		"metrics":["server_response_time","percentile95","percentile99"],"required_checks":["latency","shape"]}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, d)
	if err != nil || !slices.Equal(card.Metrics, []string{"server_response_time", "percentile95"}) ||
		!slices.Equal(card.RequiredChecks, []string{"shape"}) {
		t.Fatalf("grounded open intent %+v: %v", card, err)
	}
}

func TestPeakMinuteFollowupUsesTheVerifiedPreviousPath(t *testing.T) {
	prior := Prior{Scope: memory.Scope{Window: contract.Window{Start: 60, End: 3660}},
		Card:  Card{Client: "client", Dataset: "app-path", Servers: []string{"api"}, Metrics: []string{"server_response_time"}},
		Paths: []string{"api"}}
	input := contract.Input{"incident_text": "峰值前一分钟呢？"}
	card, _, err := Resolve(context.Background(), cardModel(`{"kind":"local_followup","required_checks":["minute"]}`), input, prior, Dictionary{})
	if err != nil || card.Kind != Local || card.Anchor != "peak" || card.AnchorServer != "api" || card.MinuteOffset != -1 ||
		card.MissingClarification != "" || card.ResolvedWindow != prior.Scope.Window {
		t.Fatalf("previous-minute intent %+v: %v", card, err)
	}
}

func TestOpenClientScopeCanDiscoverUnnamedServices(t *testing.T) {
	input := contract.Input{"incident_text": "排查 client 访问各服务时的时延异常。",
		"query_window": contract.Object{"start": 60, "end": 3660}}
	model := cardModel(`{"kind":"open_investigation","client":"client","metrics":["server_response_time"],
		"missing_clarification":"请指定服务名。"}`)
	card, _, err := Resolve(context.Background(), model, input, Prior{}, Dictionary{})
	if err != nil || card.Kind != Open || card.Client != "client" || card.MissingClarification != "" {
		t.Fatalf("open client scope %+v: %v", card, err)
	}
}
