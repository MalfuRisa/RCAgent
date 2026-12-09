package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type pair struct {
	key string
	raw json.RawMessage
}

func items(raw json.RawMessage) ([]pair, bool, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil {
		return nil, false, err
	}
	object := first == json.Delim('{')
	if !object && first != json.Delim('[') {
		return nil, false, errors.New("value is not a container")
	}
	var out []pair
	for d.More() {
		key := strconv.Itoa(len(out))
		if object {
			t, err := d.Token()
			if err != nil {
				return nil, false, err
			}
			key = t.(string)
		}
		var value json.RawMessage
		if err = d.Decode(&value); err != nil {
			return nil, false, err
		}
		out = append(out, pair{key, value})
	}
	return out, object, nil
}

func Pointer(raw json.RawMessage, pointer string) (json.RawMessage, error) {
	if pointer == "" {
		return raw, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, errors.New("JSON Pointer must start with /")
	}
	for _, part := range strings.Split(pointer[1:], "/") {
		key := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		children, _, err := items(raw)
		if err != nil {
			return nil, err
		}
		var next json.RawMessage
		for _, child := range children {
			if child.key == key {
				next = child.raw
				break
			}
		}
		if next == nil {
			return nil, fmt.Errorf("JSON Pointer does not contain segment %q", key)
		}
		raw = next
	}
	return raw, nil
}
func EscapePointer(key string) string {
	return strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

type ReadRequest struct {
	SourceID string `json:"source_id"`
	Pointer  string `json:"pointer"`
	Offset   int    `json:"offset"`
	Limit    int    `json:"limit"`
	MaxChars int    `json:"max_chars"`
}

func (a *Archive) CanRead(id, pointer string) bool {
	a.mu.RLock()
	source, ok := a.sources[id]
	a.mu.RUnlock()
	if !ok {
		return false
	}
	_, err := Pointer(source.Raw, pointer)
	return err == nil
}

func (a *Archive) Read(req ReadRequest) (contract.Object, error) {
	if req.Offset < 0 || req.Limit <= 0 || req.MaxChars <= 0 {
		return nil, errors.New("offset >= 0, limit and max_chars > 0 required")
	}
	source, ok := a.Get(req.SourceID)
	if !ok {
		return nil, errors.New("Unknown source_id in this investigation scope")
	}
	raw, err := Pointer(source.Raw, req.Pointer)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err = contract.Decode(raw, &decoded); err != nil {
		return nil, err
	}
	retval := pageCounts(source)
	retval["source_id"], retval["pointer"] = req.SourceID, req.Pointer
	if source.Origin != nil {
		retval["historical"], retval["origin"] = true, source.Origin
	}
	var selected any
	end, size, unit := 1, 1, "scalar"
	switch v := decoded.(type) {
	case string:
		runes := []rune(v)
		size, unit = len(runes), "unicode_characters"
		if req.Offset > size {
			return nil, errors.New("offset out of range")
		}
		end = req.Offset + min(size-req.Offset, req.Limit, req.MaxChars)
		selected = string(runes[req.Offset:end])
	case []any, map[string]any:
		child, object, err := items(raw)
		if err != nil {
			return nil, err
		}
		size, unit = len(child), "items"
		if req.Offset > size {
			return nil, errors.New("offset out of range")
		}
		selected, end = selectPage(child, object, req)
	default:
		if req.Offset > 1 {
			return nil, errors.New("offset out of range")
		}
		if req.Offset == 0 {
			selected = v
		}
	}
	retval["range"], retval["range_unit"] = []int{req.Offset, end}, unit
	retval["items_or_text"], retval["returned_count"] = selected, end-req.Offset
	retval["truncated"], retval["next_offset"] = end < size, nil
	if end < size {
		retval["next_offset"] = end
	}
	retval["read_entry"] = contract.Object{"source_id": req.SourceID, "pointer": req.Pointer}
	return retval, nil
}

func selectPage(input []pair, object bool, req ReadRequest) (any, int) {
	selection := []any{}
	next := req.Offset
	size := 2
	for _, item := range input[req.Offset : req.Offset+min(req.Limit, len(input)-req.Offset)] {
		var value any
		_ = contract.Decode(item.raw, &value)
		if object {
			value = []any{item.key, value}
		}
		text, _ := contract.PythonJSON(value)
		count := utf8.RuneCount(text)
		if len(selection) > 0 {
			count += 2
		}
		if size+count > req.MaxChars {
			break
		}
		selection = append(selection, value)
		size += count
		next++
	}
	if next == req.Offset && next < len(input) {
		item := input[next]
		var value any
		_ = contract.Decode(item.raw, &value)
		if object {
			value = []any{item.key, value}
		}
		preview, _ := contract.PythonJSON(value)
		runes := []rune(string(preview))
		return []contract.Object{{"oversized_item": true,
			"read_entry": contract.Object{"source_id": req.SourceID, "pointer": req.Pointer + "/" + EscapePointer(item.key),
				"offset": 0, "limit": req.MaxChars, "max_chars": req.MaxChars},
			"preview": string(runes[:min(len(runes), req.MaxChars)]), "preview_is_fragment": true}}, next + 1
	}
	if object {
		ret := contract.Object{}
		for _, item := range selection {
			value := item.([]any)
			ret[value[0].(string)] = value[1]
		}
		return ret, next
	}
	return selection, next
}

func pageCounts(s Source) contract.Object {
	var raw contract.Object
	if contract.Decode(s.Raw, &raw) != nil {
		return contract.Object{}
	}
	structured, _ := Pointer(s.Raw, "/structuredContent")
	candidates := []json.RawMessage{structured}
	for _, block := range contract.List(raw["content"]) {
		candidates = append(candidates, json.RawMessage(contract.String(contract.Map(block)["text"])))
	}
	for _, candidate := range candidates {
		var c contract.Object
		if contract.Decode(candidate, &c) != nil {
			continue
		}
		meta := contract.Map(contract.Map(c["meta"])["pagination"])
		business := false
		switch s.Tool {
		case "insights_query_list", "insights_query_metric", "insights_list_cpu_events", "insights_flow_log_detail", "insights_app_log_detail":
			business = true
		}
		if !business && meta["count_kind"] != "business_rows" {
			continue
		}
		data, pointer := contract.Map(c["data"]), "/data/list/0"
		if data == nil {
			data, pointer = c, "/list/0"
		}
		rows, ok := data["list"].([]any)
		if !ok {
			continue
		}
		fields := []string{}
		if len(rows) > 0 {
			first, _ := Pointer(candidate, pointer)
			if keys, object, err := items(first); err == nil && object {
				for _, field := range keys {
					fields = append(fields, field.key)
				}
			}
		}
		ret := contract.Object{"returned_rows": len(rows), "backend_total": data["total"], "returned_fields": fields}
		if meta != nil {
			ret["pagination"] = meta
		}
		return ret
	}
	return contract.Object{}
}
