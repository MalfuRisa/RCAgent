// Package replay runs fixed archived MCP responses without contacting a monitor.
package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

type fixture struct {
	ID         string            `json:"id"`
	Window     contract.Window   `json:"window"`
	Turns      []turnFixture     `json:"turns"`
	Expected   contract.Object   `json:"expected"`
	References map[string]string `json:"references"`
}
type turnFixture struct {
	Turn     int         `json:"turn"`
	Input    string      `json:"input"`
	Resume   bool        `json:"resume_previous_incident"`
	Receipts []recording `json:"receipts"`
}
type recording struct {
	ID        string          `json:"source_id"`
	Family    string          `json:"family"`
	Tool      string          `json:"tool"`
	Arguments contract.Object `json:"arguments"`
	Status    string          `json:"status"`
	Response  string          `json:"response"`
}

type fixtureServer struct {
	dir    string
	active atomic.Pointer[turnFixture]
	misses atomic.Int64
	served sync.Map
}

type recordedQuery struct {
	turn *turnFixture
	tool string
	args string
}

func (f *fixtureServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/mcp" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var request struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params contract.Object `json:"params"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil || contract.Decode(raw, &request) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if request.Method == "notifications/initialized" || request.Method == "notifications/cancelled" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	out := contract.Object{"jsonrpc": "2.0", "id": request.ID}
	switch request.Method {
	case "initialize":
		out["result"] = contract.Object{"protocolVersion": "2025-06-18", "capabilities": contract.Object{"tools": contract.Object{}},
			"serverInfo": contract.Object{"name": "rcagent-recorded-business", "version": "1"}}
	case "tools/list":
		out["result"] = contract.Object{"tools": recordedTools(f.active.Load())}
	case "tools/call":
		name := contract.String(request.Params["name"])
		args := contract.Map(request.Params["arguments"])
		if recording := f.find(name, args); recording != nil {
			body, err := readFile(f.dir, recording.Response)
			if err != nil || !json.Valid(body) {
				out["error"] = contract.Object{"code": -32603, "message": "invalid recorded receipt"}
			} else {
				out["result"] = json.RawMessage(body)
				f.served.Store(recordedQuery{f.active.Load(), name, replayQueryKey(name, args)}, true)
			}
		} else {
			f.misses.Add(1)
			out["error"] = contract.Object{"code": -32602, "message": "recording_not_found"}
		}
	default:
		out["error"] = contract.Object{"code": -32601, "message": "unsupported replay operation"}
	}
	body, err := contract.JSON(out)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
func (f *fixtureServer) find(name string, args contract.Object) *recording {
	t := f.active.Load()
	if t == nil {
		return nil
	}
	before, _ := contract.JSON(args)
	query := replayQueryKey(name, args)
	var equivalent *recording
	for _, entry := range t.Receipts {
		if entry.Family != "business" || entry.Tool != name {
			continue
		}
		after, _ := contract.JSON(entry.Arguments)
		if string(before) == string(after) {
			return &entry
		}
		if equivalent == nil && query == replayQueryKey(name, entry.Arguments) {
			equivalent = &entry
		}
	}
	return equivalent
}

func replayQueryKey(name string, args contract.Object) string {
	if renderingOption(name) {
		// Chart rendering options do not change which observations were queried.
		args = maps.Clone(args)
		delete(args, "chartFormat")
	}
	key, _ := contract.JSON(args)
	return string(key)
}

func recordedTools(turn *turnFixture) []mcp.Tool {
	available := map[string][]contract.Object{}
	if turn != nil {
		for _, receipt := range turn.Receipts {
			if receipt.Family == "business" {
				available[receipt.Tool] = append(available[receipt.Tool], receipt.Arguments)
			}
		}
	}
	props := map[string]string{
		"insights_metric_history": `"datasetId":{"type":"string"},"metrics":{"type":"array","items":{"type":"string"}},"client":{"type":"string"},"server":{"type":"string"},"chartFormat":{"type":"string"}`,
		"insights_query_metrics":  `"plans":{"type":"array","minItems":1,"items":{"type":"object"}},"chartFormat":{"type":"string"}`,
		"insights_find_anomalies": `"datasets":{"type":"array"},"metrics":{"type":"array"},"filters":{"type":"array"},"minRows":{"type":"integer"}`,
		"insights_list_paths":     `"datasetId":{"type":"string"},"filters":{"type":"array"},"limit":{"type":"integer"}`,
	}
	required := map[string]string{
		"insights_metric_history": `,"datasetId","metrics","server"`,
		"insights_query_metrics":  `,"plans"`,
		"insights_find_anomalies": `,"filters"`,
		"insights_list_paths":     `,"filters"`,
	}
	tools := []mcp.Tool{}
	for _, name := range mcp.ReadTools(mcp.Business) {
		candidates := available[name]
		if len(candidates) == 0 {
			continue
		}
		schema := `{"type":"object"}`
		if p, ok := props[name]; ok {
			schema = `{"type":"object","properties":{` + p +
				`,"time":{"type":"object","required":["start","end"],"properties":{"start":{"type":"integer"},"end":{"type":"integer"}}}},"required":["time"` + required[name] + `]}`
		}
		var parameters contract.Object
		_ = contract.Decode([]byte(schema), &parameters)
		fields := contract.Map(parameters["properties"])
		if fields == nil {
			fields = contract.Object{}
		}
		for _, args := range candidates {
			for key := range args {
				if fields[key] == nil {
					fields[key] = contract.Object{}
				}
			}
		}
		parameters["properties"], parameters["additionalProperties"] = fields, false
		parameters["anyOf"] = recordedShapes(name, candidates)
		wire, _ := contract.JSON(parameters)
		examples, _ := contract.JSON(candidates)
		description := "离线回放工具。只接受本轮录制查询实参，保留过滤、窗口和目标。有效参数对象列表：" + string(examples)
		tools = append(tools, mcp.Tool{Name: name, Description: description, InputSchema: wire})
	}
	return tools
}

func recordedShapes(name string, candidates []contract.Object) []contract.Object {
	options := []contract.Object{}
	for _, args := range candidates {
		props := contract.Object{}
		required := []string{}
		for key, value := range args {
			if key == "chartFormat" && renderingOption(name) {
				continue
			}
			props[key] = contract.Object{"const": value}
			required = append(required, key)
		}
		if renderingOption(name) {
			props["chartFormat"] = contract.Object{"type": "string"}
		}
		slices.Sort(required)
		options = append(options, contract.Object{"properties": props, "required": required, "additionalProperties": false})
	}
	return options
}

func renderingOption(name string) bool {
	switch name {
	case "insights_metric_history", "insights_query_metrics", "insights_generate_dashboard":
		return true
	default:
		return false
	}
}
func readFile(root, name string) ([]byte, error) {
	if !filepath.IsLocal(name) || name == "." {
		return nil, errors.New("invalid fixture path")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, name))
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(relative) {
		return nil, errors.New("fixture escapes its case directory")
	}
	return os.ReadFile(path)
}
func decodeFile(root, name string, target any) error {
	raw, err := readFile(root, name)
	if err != nil {
		return err
	}
	err = contract.Decode(raw, target)
	if err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}
func caseDirectory(root, id string) (string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(filepath.Base(root), "offline-data") {
		root = filepath.Join(root, "cases")
	}
	path, err := filepath.EvalSymlinks(filepath.Join(root, id))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel != id {
		return "", errors.New("case directory escapes its fixture root")
	}
	return path, nil
}
