package archive

import (
	"maps"
	"sync"
	"unicode/utf8"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

// ReadBudget accounts for the JSON receipts visible within one model reply.
type ReadBudget struct {
	mu                            sync.Mutex
	limit, used, calls, truncated int
}

func NewReadBudget(limit int) *ReadBudget { return &ReadBudget{limit: max(1, limit)} }
func (b *ReadBudget) card() contract.Object {
	return contract.Object{"limit": b.limit, "used": b.used, "remaining": max(0, b.limit-b.used),
		"calls": b.calls, "truncated": b.truncated}
}
func (b *ReadBudget) Apply(req ReadRequest, result contract.Object) contract.Object {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	visible := maps.Clone(result)
	visible["visible_budget"] = b.card()
	size := visibleChars(visible)
	remaining := max(0, b.limit-b.used)
	if size <= remaining {
		b.used += size
		return visible
	}
	b.truncated++
	offset := result["next_offset"]
	if offset == nil && result["range_unit"] != "scalar" {
		if bounds, ok := result["range"].([]int); ok && len(bounds) == 2 {
			offset = bounds[1]
		}
	}
	next := contract.Object{"source_id": req.SourceID, "pointer": req.Pointer, "offset": offset, "max_chars": max(256, remaining)}
	out := contract.Object{"source_id": req.SourceID, "pointer": req.Pointer, "range": result["range"], "range_unit": result["range_unit"],
		"returned_count": result["returned_count"], "truncated": true, "next_offset": offset,
		"read_entry": contract.Object{"source_id": req.SourceID, "pointer": req.Pointer}, "next": next, "visible_budget": b.card(),
		"notice": "This response's visible read budget is exhausted; content omitted. Continue with next.offset or narrow the JSON Pointer in a later response."}
	if visibleChars(out) > remaining {
		out = contract.Object{"source_id": req.SourceID, "pointer": req.Pointer, "truncated": true, "next": next,
			"visible_budget": b.card(), "notice": "Visible read budget exhausted."}
	}
	b.used += visibleChars(out)
	return out
}
func visibleChars(value any) int {
	data, _ := contract.PythonJSON(value)
	return utf8.RuneCount(data)
}
