package replay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
)

var selection = []string{"prd50-dual-path", "prd53-multiturn", "prd56-peak-followup", "prd50-open", "prd56-open"}

type Metrics struct {
	Seconds  *float64 `json:"elapsed_seconds,omitempty"`
	Rounds   *int     `json:"model_rounds,omitempty"`
	Input    *int64   `json:"input_tokens,omitempty"`
	Output   *int64   `json:"output_tokens,omitempty"`
	HitRate  *float64 `json:"cache_hit_rate,omitempty"`
	Business int      `json:"business_queries"`
	MCP      int      `json:"all_mcp_calls"`
}
type TurnResult struct {
	Seq     int     `json:"turn"`
	Go      Metrics `json:"go"`
	Python  Metrics `json:"python"`
	Archive string  `json:"archive"`
}
type Item struct {
	Name   string `json:"check"`
	Passed bool   `json:"passed"`
}
type CaseResult struct {
	ID     string       `json:"id"`
	Checks []Item       `json:"checks"`
	Turns  []TurnResult `json:"turns"`
}
type Result struct {
	Cases  []CaseResult `json:"cases"`
	Passed int          `json:"passed"`
	Total  int          `json:"total"`
	Mode   string       `json:"mode"`
	Output string       `json:"output"`
}

func Run(ctx context.Context, root, output string, liveModel bool, progress io.Writer) (Result, error) {
	res := Result{Mode: "scripted_model", Total: len(selection)}
	if liveModel {
		res.Mode = "configured_model"
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return res, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return res, err
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return res, err
	}
	if err = safeOutput(root, output); err != nil {
		return res, err
	}
	if err = os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		return res, err
	}
	if err = os.Mkdir(output, 0700); err != nil {
		return res, err
	}
	res.Output = output
	var failed error
	for _, id := range selection {
		dir, err := caseDirectory(root, id)
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		c, err := runCase(ctx, dir, filepath.Join(output, id), id, liveModel)
		res.Cases = append(res.Cases, c)
		pass, total := scoreCount(c)
		if err == nil && pass == total && total != 0 {
			res.Passed++
		} else if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", id, err))
		}
		if progress != nil {
			fmt.Fprintf(progress, "%s %d/%d\n", id, pass, total)
		}
	}
	redactor := archive.NewRedactor()
	if err = archive.WriteJSON(filepath.Join(output, "comparison.json"), res, redactor); err != nil {
		return res, errors.Join(failed, err)
	}
	if err = archive.AtomicWrite(filepath.Join(output, "comparison.md"), []byte(comparison(res))); err != nil {
		return res, errors.Join(failed, err)
	}
	if res.Passed != res.Total {
		failed = errors.Join(failed, fmt.Errorf("%d of %d replay cases passed", res.Passed, res.Total))
	}
	return res, failed
}
func safeOutput(input, output string) error {
	readonly := input
	if filepath.Base(readonly) == "cases" {
		readonly = filepath.Dir(readonly)
	}
	if filepath.Base(readonly) == "offline-data" && filepath.Base(filepath.Dir(readonly)) == "var" {
		readonly = filepath.Dir(filepath.Dir(readonly))
	}
	existing := output
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			relation, err := filepath.Rel(readonly, resolved)
			if err == nil && filepath.IsLocal(relation) {
				return errors.New("replay output must be outside the read-only reference repository")
			}
			return nil
		}
		parent := filepath.Dir(existing)
		if !os.IsNotExist(err) || parent == existing {
			return err
		}
		existing = parent
	}
}
func runCase(ctx context.Context, dir, output, id string, liveModel bool) (CaseResult, error) {
	f, err := loadFixture(dir, id)
	if err != nil {
		return CaseResult{ID: id}, err
	}
	server := &fixtureServer{dir: dir}
	http := httptest.NewServer(server)
	defer http.Close()
	return runGoCase(ctx, dir, output, http.URL+"/mcp", f, server, liveModel)
}

func loadFixture(dir, id string) (fixture, error) {
	var f fixture
	if err := decodeFile(dir, "case.json", &f); err != nil {
		return f, err
	}
	if f.ID != id || len(f.Turns) == 0 {
		return f, errors.New("case ID or turns mismatch")
	}
	return f, nil
}

func runGoCase(ctx context.Context, dir, output, endpoint string, f fixture, server *fixtureServer, liveModel bool) (CaseResult, error) {
	out := CaseResult{ID: f.ID}
	route := func(key string) string {
		switch key {
		case "RCAGENT_MCP_PROFILE":
			return "business"
		case "RCAGENT_BUSINESS_MCP_URL":
			return endpoint
		case "RCAGENT_WORKSPACE_ROOT":
			return output
		}
		if liveModel && (strings.HasPrefix(key, "RCAGENT_LLM_") || key == "OPENAI_API_KEY") {
			return os.Getenv(key)
		}
		return ""
	}
	conf, err := config.From(route)
	if err != nil {
		return out, err
	}
	model := &scripted{id: f.ID}
	options := engine.Options{Owner: "offline-replay"}
	if liveModel {
		options.Model = &recordedModel{backend: llm.ConfiguredRouter(conf), fixtures: server}
	} else {
		options.Model = model
	}
	service, err := engine.New(ctx, conf, options)
	if err != nil {
		return out, err
	}
	defer service.Close()
	delivery := []engine.Delivery{}
	for _, turn := range f.Turns {
		var input contract.Input
		if err = decodeFile(dir, turn.Input, &input); err != nil {
			return out, err
		}
		if turn.Resume {
			if len(delivery) == 0 {
				return out, errors.New("a follow-up requires a delivered previous turn")
			}
			input["incident_id"] = delivery[len(delivery)-1].IncidentID
		}
		if model.client == "" {
			model.client = contract.String(input["target_resource"])
			for _, e := range turn.Receipts {
				if c := contract.String(e.Arguments["client"]); c != "" {
					model.client = c
					break
				}
			}
		}
		model.turn = turn
		server.active.Store(&turn)
		start := time.Now()
		ad, err := service.Admit(ctx, input)
		if err != nil {
			return out, err
		}
		d, err := service.Execute(ctx, ad, input, "", nil)
		if err != nil {
			return out, err
		}
		elapsed := time.Since(start).Seconds()
		out.Turns = append(out.Turns, TurnResult{turn.Turn, goMetrics(d.Report, elapsed), baseline(dir, f, turn), d.Root})
		delivery = append(delivery, d)
	}
	out.Checks = scorer{store: service.Memory, owner: service.Owner}.score(dir, f, delivery)
	if misses := server.misses.Load(); misses > 0 {
		out.Checks = append(out.Checks, Item{fmt.Sprintf("%d 未匹配录制查询", misses), false})
	}
	return out, nil
}
func goMetrics(r engine.Report, seconds float64) Metrics {
	m := Metrics{Seconds: &seconds, Rounds: &r.Counts.ModelRounds, HitRate: r.TokenUsage.HitRate,
		Business: r.Counts.BusinessCalls, MCP: r.Counts.MCPCalls}
	if r.TokenUsage.UsageRounds > 0 {
		m.Input, m.Output = &r.TokenUsage.Input, &r.TokenUsage.Output
	}
	return m
}
