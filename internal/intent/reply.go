package intent

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type modelCheck struct {
	Name         string `json:"check"`
	Anchor       string `json:"anchor"`
	AnchorServer string `json:"anchor_server"`
	FocusServer  string `json:"focus_server"`
	Minute       int64  `json:"minute"`
	MinuteOffset int    `json:"minute_offset"`
}

func decodeCard(text string) (Card, error) {
	var reply struct {
		Card
		Checks []json.RawMessage `json:"required_checks"`
	}
	if err := contract.Decode([]byte(jsonBody(text)), &reply); err != nil {
		return Card{}, fmt.Errorf("decode IntentCard: %w", err)
	}
	card := reply.Card
	var selected modelCheck
	priority := len(anchorChecks)
	for _, item := range reply.Checks {
		var name string
		if err := contract.Decode(item, &name); err == nil {
			addCheckName(&card, name)
			continue
		}
		var check modelCheck
		if err := contract.Decode(item, &check); err != nil || check.Name == "" {
			return Card{}, fmt.Errorf("IntentCard required_checks must contain check names")
		}
		addCheckName(&card, check.Name)
		rank := slices.Index(anchorChecks, check.Name)
		if rank >= 0 && rank < priority && (check.Anchor != "" || check.AnchorServer != "" || check.Minute > 0 || check.FocusServer != "") {
			selected, priority = check, rank
		}
	}
	if card.Anchor == "" {
		card.Anchor = selected.Anchor
	}
	if card.AnchorServer == "" {
		card.AnchorServer = selected.AnchorServer
	}
	if card.FocusServer == "" {
		card.FocusServer = selected.FocusServer
	}
	if card.Minute == 0 {
		card.Minute = selected.Minute
	}
	if card.MinuteOffset == 0 {
		card.MinuteOffset = selected.MinuteOffset
	}
	return card, nil
}

// A comparison or requested sample determines the common anchor. Per-path
// peaks are derived independently from their original series.
var anchorChecks = []string{"same_minute_direction", "single_direction", "minute", "synchrony", "peak", "peak_and_adjacent"}

func addCheckName(card *Card, name string) {
	if name != "" && !slices.Contains(card.RequiredChecks, name) {
		card.RequiredChecks = append(card.RequiredChecks, name)
	}
}
