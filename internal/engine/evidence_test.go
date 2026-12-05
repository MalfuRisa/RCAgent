package engine

import (
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
)

func TestRateAtPeakDistinguishesWindowBoundaryFromMissingSample(t *testing.T) {
	const server = "10.60.226.43"
	for _, tc := range []struct {
		name        string
		offset      int64
		wantMissing string
	}{
		{"start of window", 0, ""},
		{"no previous sample within window", 60, server + " request_rate rate_before_peak 缺少口径一致的原文证据"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peak := testWindow.Start + tc.offset
			sample := archive.Sample{Time: peak, Value: 0.7, Pointer: "/points/0"}
			latency := trace{Series: archive.Series{SeriesScope: archive.SeriesScope{Window: testWindow, Step: 60, Metric: "server_response_time", Unit: "µs"},
				Path: archive.Path{Client: "client", Server: server}}, peak: sample}
			rate := latency
			rate.Metric, rate.Unit = "request_rate", "/s"
			rate.Samples = map[int64]archive.Sample{peak: sample}
			card := intent.Card{ResolvedWindow: testWindow}
			var result Assessment
			evaluate(&result, card, &latency, nil, 0, server, "server_response_time", "rate_at_peak", []trace{rate}, nil)
			if len(result.Cards) != 1 || result.Cards[0].Kind != "rate_at_peak" || result.Cards[0].Value != 0.7 {
				t.Fatalf("evidence cards = %+v", result.Cards)
			}
			if result.Checks[0] != (Check{"rate_at_peak", server, "request_rate", "checked"}) {
				t.Fatalf("rate check = %+v", result.Checks)
			}
			if tc.wantMissing == "" {
				if len(result.Missing) != 0 || len(result.Checks) != 1 {
					t.Fatalf("window boundary treated as missing data: %+v", result)
				}
			} else if len(result.Missing) != 1 || result.Missing[0] != tc.wantMissing || result.Checks[1].Name != "rate_before_peak" {
				t.Fatalf("incorrect missing sample check: %+v", result)
			}
		})
	}
}
