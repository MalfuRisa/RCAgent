// Package contract contains values shared by the CLI, web and protocol layers.
package contract

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

type Object = map[string]any

func Decode(data []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

// JSON uses unescaped Unicode. PythonJSON additionally uses the separators
// in Python's on-disk request and account digests.
func JSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func PythonJSON(value any) ([]byte, error) {
	data, err := JSON(value)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if b == '\\' && inString && i+1 < len(data) {
			switch {
			case bytes.HasPrefix(data[i:], []byte("\\u2028")):
				out.WriteRune('\u2028')
				i += 5
			case bytes.HasPrefix(data[i:], []byte("\\u2029")):
				out.WriteRune('\u2029')
				i += 5
			default:
				out.WriteByte(b)
				i++
				out.WriteByte(data[i])
			}
			continue
		}
		out.WriteByte(b)
		if b == '"' {
			inString = !inString
		}
		if !inString && (b == ',' || b == ':') {
			out.WriteByte(' ')
		}
	}
	return out.Bytes(), nil
}

func Map(v any) Object {
	item, _ := v.(map[string]any)
	return item
}
func List(v any) []any {
	items, _ := v.([]any)
	return items
}
func String(v any) string {
	s, _ := v.(string)
	return s
}
func Int(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		if n >= math.MinInt64 && n < math.MaxInt64 && math.Trunc(n) == n {
			return int64(n), true
		}
	}
	return 0, false
}
func Float(v any) (float64, bool) {
	var n float64
	switch x := v.(type) {
	case int:
		n = float64(x)
	case int64:
		n = float64(x)
	case float64:
		n = x
	case json.Number:
		var err error
		n, err = x.Float64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return n, !math.IsInf(n, 0) && !math.IsNaN(n)
}

func Strings(v any) []string {
	if values, ok := v.([]string); ok {
		return values
	}
	var out []string
	for _, x := range List(v) {
		if s := String(x); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func ID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

type Window struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

func (w Window) Valid() bool { return w.Start > 0 && w.End > w.Start }
func (w Window) Contains(v Window) bool {
	return w.Valid() && v.Valid() && v.Start >= w.Start && v.End <= w.End
}
func Unix(v any) (int64, error) {
	if value, ok := Int(v); ok && value > 0 {
		return value, nil
	}
	if value, ok := v.(string); ok {
		d, err := time.Parse(time.RFC3339Nano, value)
		if err == nil && d.Unix() > 0 {
			return d.Unix(), nil
		}
	}
	return 0, errors.New("expected positive Unix seconds or RFC3339 time with a timezone")
}

func ParseWindow(first, last any) (Window, error) {
	start, err := Unix(first)
	if err != nil {
		return Window{}, fmt.Errorf("start: %w", err)
	}
	end, err := Unix(last)
	if err != nil {
		return Window{}, fmt.Errorf("end: %w", err)
	}
	w := Window{start, end}
	if !w.Valid() {
		return Window{}, errors.New("time window must end after its start")
	}
	return w, nil
}

type Input Object

func (i Input) Question() string {
	for _, key := range []string{"incident_text", "task", "app_summary"} {
		if s := strings.TrimSpace(String(i[key])); s != "" {
			return s
		}
	}
	if q := Map(i["metric_query"]); String(q["client"]) != "" && len(Strings(q["servers"])) > 0 && len(Strings(q["metrics"])) > 0 {
		return "查询 " + String(q["client"]) + " → " + strings.Join(Strings(q["servers"]), ", ") + " 的 " + strings.Join(Strings(q["metrics"]), ", ")
	}
	return ""
}
func (i Input) HasProse() bool {
	return strings.TrimSpace(String(i["incident_text"])+String(i["task"])+String(i["app_summary"])) != ""
}
func (i Input) Window() (Window, error) {
	if i["query_window"] == nil {
		return Window{}, nil
	}
	w := Map(i["query_window"])
	if w["start"] != nil || w["end"] != nil {
		return ParseWindow(w["start"], w["end"])
	}
	return ParseWindow(w["start_time"], w["end_time"])
}

func (i Input) Deadline(now time.Time) (time.Time, error) {
	if i["deadline"] == nil {
		return time.Time{}, nil
	}
	value, ok := Float(i["deadline"])
	if !ok || value >= float64(math.MaxInt64) || value <= float64(now.UnixNano())/1e9 {
		return time.Time{}, errors.New("deadline must be finite future Unix seconds")
	}
	seconds, fraction := math.Modf(value)
	return time.Unix(int64(seconds), int64(fraction*1e9)), nil
}

func Index(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || strconv.Itoa(n) != s {
		return 0, errors.New("invalid array index")
	}
	return n, nil
}
