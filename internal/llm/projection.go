package llm

import (
	"maps"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// SourceLookup checks that a source and its pointer can be read in the run.
type SourceLookup func(id, pointer string) bool

// LocalProjection trims the current view, including the newest settled group.
// Callers activate it only after measuring the resulting model request.
func (s Stack) LocalProjection(readable SourceLookup) Stack {
	s.view, _ = trimGroups(s.view, len(s.view), readable)
	s.progressSources = readable
	return s
}

// LocalProjectionWithFacts trims long tool replies and reconciles the
// consolidated verified-facts card when a reconciler is configured.
func (s Stack) LocalProjectionWithFacts(readable SourceLookup) Stack {
	s.view, _ = trimGroups(s.view, len(s.view), readable)
	s.progressSources = readable
	if s.reconciler == nil {
		return s
	}
	consolidated := s.reconciler.Consolidate()
	if len(consolidated.FactIDs) == 0 {
		return s
	}
	// If an existing summary navigation card is already in view, update its
	// verified_facts field in-place without dropping its process summary.
	var kept [][]Message
	var keptIDs [][]string
	updatedSummary := false
	for i, group := range s.view {
		kind := consolidatedKind(group)
		if kind == "程序核实事实表" {
			continue
		}
		if kind == "旧轮摘要，仅供导航" && !updatedSummary {
			if updated, ok := updateSummaryCardFacts(group[0].Content, consolidated.Card); ok {
				updatedSummary = true
				kept = append(kept, []Message{{Role: "user", Content: updated}})
				keptIDs = append(keptIDs, slices.Clone(consolidated.FactIDs))
				continue
			}
		}
		kept = append(kept, group)
		if i < len(s.viewFactIDs) {
			keptIDs = append(keptIDs, s.viewFactIDs[i])
		} else {
			keptIDs = append(keptIDs, nil)
		}
	}
	if updatedSummary {
		s.view = kept
		s.viewFactIDs = keptIDs
		return s
	}
	raw, err := contract.JSON(consolidated.Card)
	if err != nil {
		return s
	}
	factGroup := []Message{{Role: "user", Content: string(raw)}}
	if len(kept) > 1 {
		cut := len(kept) - 1
		s.view = append(slices.Clone(kept[:cut]), factGroup)
		s.view = append(s.view, kept[cut:]...)
		s.viewFactIDs = append(slices.Clone(keptIDs[:cut]), slices.Clone(consolidated.FactIDs))
		s.viewFactIDs = append(s.viewFactIDs, keptIDs[cut:]...)
	} else {
		s.view = append([][]Message{factGroup}, kept...)
		s.viewFactIDs = append([][]string{slices.Clone(consolidated.FactIDs)}, keptIDs...)
	}
	return s
}

func consolidatedKind(group []Message) string {
	if len(group) != 1 || group[0].Role != "user" {
		return ""
	}
	var obj contract.Object
	if contract.Decode([]byte(group[0].Content), &obj) != nil {
		return ""
	}
	return contract.String(obj["kind"])
}

func updateSummaryCardFacts(content string, card any) (string, bool) {
	var obj contract.Object
	if contract.Decode([]byte(content), &obj) != nil {
		return "", false
	}
	obj["verified_facts"] = card
	encoded, err := contract.JSON(obj)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func trimGroups(groups [][]Message, end int, readable SourceLookup) ([][]Message, bool) {
	if readable == nil {
		return groups, false
	}
	var view [][]Message
	for i, group := range groups[:end] {
		var copyGroup []Message
		for j, message := range group {
			if message.Role != "tool" {
				continue
			}
			content := trimObject(message.Content, func(value contract.Object) (contract.Object, bool) {
				return trimTool(value, readable)
			})
			if content == message.Content {
				continue
			}
			if copyGroup == nil {
				copyGroup = slices.Clone(group)
			}
			copyGroup[j].Content = content
		}
		if copyGroup == nil {
			continue
		}
		if view == nil {
			view = slices.Clone(groups)
		}
		view[i] = copyGroup
	}
	if view == nil {
		return groups, false
	}
	return view, true
}

func trimObject(content string, trim func(contract.Object) (contract.Object, bool)) string {
	var raw contract.Object
	if contract.Decode([]byte(content), &raw) != nil {
		return content
	}
	view, changed := trim(raw)
	if !changed {
		return content
	}
	if data, err := contract.JSON(view); err == nil && len(data) < len(content) {
		return string(data)
	}
	return content
}

func trimTool(raw contract.Object, readable SourceLookup) (contract.Object, bool) {
	if card, changed := trimSource(raw, readable); changed {
		return card, true
	}
	if structured := contract.Map(raw["structuredContent"]); structured != nil {
		if card, changed := trimSource(structured, readable); changed {
			view := maps.Clone(raw)
			view["structuredContent"] = card
			return view, true
		}
	}
	return trimFacts(raw, readable, "stage_facts")
}

func trimProgress(progress string, readable SourceLookup) string {
	return trimObject(progress, func(raw contract.Object) (contract.Object, bool) {
		return trimFacts(raw, readable, "facts", "recent_facts")
	})
}

func trimFacts(raw contract.Object, readable SourceLookup, fields ...string) (contract.Object, bool) {
	var view contract.Object
	for _, field := range fields {
		list := contract.List(raw[field])
		var compact []any
		for i, item := range list {
			card, changed := trimSource(contract.Map(item), readable)
			if !changed {
				continue
			}
			if compact == nil {
				compact = slices.Clone(list)
			}
			compact[i] = card
		}
		if compact != nil {
			if view == nil {
				view = maps.Clone(raw)
			}
			view[field] = compact
		}
	}
	return view, view != nil
}

var sourceExcerpts = []string{"preview", "items_or_text", "paths", "metrics", "checked",
	"anomalies", "panels", "constructed_requests", "constructed_filters"}

func trimSource(raw contract.Object, readable SourceLookup) (contract.Object, bool) {
	id := contract.String(raw["source_id"])
	entry := contract.Map(raw["read_entry"])
	if id == "" || (entry != nil && entry["source_id"] != id) {
		return nil, false
	}
	pointer := contract.String(entry["pointer"])
	if pointer == "" {
		pointer = contract.String(raw["pointer"])
	}
	if !readable(id, pointer) {
		return nil, false
	}
	var card contract.Object
	for _, key := range sourceExcerpts {
		if _, present := raw[key]; present {
			if card == nil {
				card = maps.Clone(raw)
			}
			delete(card, key)
		}
	}
	if card == nil {
		return nil, false
	}
	if entry == nil {
		card["read_entry"] = contract.Object{"source_id": id, "pointer": pointer}
	}
	card["excerpt_archived"] = true
	original, _ := contract.JSON(raw)
	trimmed, _ := contract.JSON(card)
	return card, len(trimmed) < len(original)
}
