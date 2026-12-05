package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type benchmarkCase struct {
	ID      string      `json:"id"`
	Go      CaseResult  `json:"go"`
	GoError string      `json:"go_error,omitempty"`
	Python  []pythonRun `json:"python"`
}

type pythonRun struct {
	Turn           int     `json:"turn"`
	Result         string  `json:"result,omitempty"`
	ProcessSeconds float64 `json:"process_seconds"`
	CLIDirectory   string  `json:"cli_directory"`
	ExitCode       int     `json:"exit_code"`
	Misses         int64   `json:"unmatched_queries"`
	Error          string  `json:"error,omitempty"`
}

// Measure runs both real product entry points in sequence against the same
// loopback listener and recorded responses for each case.
func Measure(ctx context.Context, root, output, python, pythonRepo, single string, progress io.Writer) error {
	cases := selection
	if single != "" {
		if !slices.Contains(selection, single) {
			return fmt.Errorf("unknown benchmark case %q", single)
		}
		cases = []string{single}
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return err
	}
	pythonRepo, err = filepath.Abs(pythonRepo)
	if err != nil {
		return err
	}
	pythonRepo, err = filepath.EvalSymlinks(pythonRepo)
	if err != nil {
		return err
	}
	if os.Getenv("RCAGENT_LLM_MODEL") == "" || os.Getenv("RCAGENT_LLM_BASE_URL") == "" || os.Getenv("RCAGENT_LLM_API_KEY") == "" {
		return errors.New("set RCAGENT_LLM_MODEL, RCAGENT_LLM_BASE_URL and RCAGENT_LLM_API_KEY for both engines")
	}
	if err = safeOutput(root, output); err != nil {
		return err
	}
	if err = safeOutput(pythonRepo, output); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		return err
	}
	if err = os.Mkdir(output, 0700); err != nil {
		return err
	}
	var measured []benchmarkCase
	redact := archive.NewRedactor(os.Getenv("RCAGENT_LLM_API_KEY"))
	for _, id := range cases {
		dir, err := caseDirectory(root, id)
		if err != nil {
			return err
		}
		f, err := loadFixture(dir, id)
		if err != nil {
			return err
		}
		item, err := measureCase(ctx, dir, filepath.Join(output, id), f, python, pythonRepo, redact, progress)
		if err != nil {
			return err
		}
		measured = append(measured, item)
		if err = archive.WriteJSON(filepath.Join(output, "measurements.json"), measured, redact); err != nil {
			return err
		}
	}
	return nil
}

func measureCase(ctx context.Context, dir, output string, f fixture, python, pythonRepo string, redact archive.Redactor, progress io.Writer) (benchmarkCase, error) {
	row := benchmarkCase{ID: f.ID}
	server := &fixtureServer{dir: dir}
	listener := httptest.NewServer(server)
	defer listener.Close()
	endpoint := listener.URL + "/mcp"

	fmt.Fprintf(progress, "%s Go\n", f.ID)
	goRuns, err := runGoCase(ctx, dir, filepath.Join(output, "go"), endpoint, f, server, true)
	row.Go = goRuns
	server.misses.Store(0)
	if err != nil {
		row.GoError = redact.Text(err.Error())
	}
	pythonOutput := filepath.Join(output, "python")
	if err = os.MkdirAll(pythonOutput, 0700); err != nil {
		return row, err
	}
	incident := ""
	for _, turn := range f.Turns {
		fmt.Fprintf(progress, "%s Python %d\n", f.ID, turn.Turn)
		var input contract.Input
		if err = decodeFile(dir, turn.Input, &input); err != nil {
			return row, err
		}
		if turn.Resume && incident == "" {
			row.Python = append(row.Python, pythonRun{Turn: turn.Turn, ExitCode: -1, Error: "previous turn did not return an incident ID"})
			continue
		}
		if turn.Resume {
			input["incident_id"] = incident
		}
		server.active.Store(&turn)
		inputPath := filepath.Join(pythonOutput, fmt.Sprintf("input-%d.json", turn.Turn))
		if err = archive.WriteJSON(inputPath, input, redact); err != nil {
			return row, err
		}
		attempt, next := runPython(ctx, python, pythonRepo, pythonOutput, endpoint, inputPath, turn.Turn, redact)
		attempt.Misses = server.misses.Swap(0)
		row.Python = append(row.Python, attempt)
		incident = next
	}
	return row, nil
}

func runPython(ctx context.Context, executable, repository, root, endpoint, input string, turn int, redact archive.Redactor) (pythonRun, string) {
	dest := filepath.Join(root, fmt.Sprintf("turn-%d", turn))
	row := pythonRun{Turn: turn, CLIDirectory: dest, ExitCode: -1}
	cmd := exec.CommandContext(ctx, executable, "-B", "-X", "utf8", "-m", "local_testing.run_investigation", dest, input)
	cmd.Dir = root
	cmd.Env = pythonEnv(repository, root, endpoint)
	started := time.Now()
	output, err := cmd.CombinedOutput()
	row.ProcessSeconds = time.Since(started).Seconds()
	if cmd.ProcessState != nil {
		row.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil {
		row.Error = redact.Text(err.Error())
	}
	logPath := filepath.Join(root, fmt.Sprintf("turn-%d.log", turn))
	if err = archive.AtomicWrite(logPath, []byte(redact.Text(string(output)))); err != nil {
		row.Error = fmt.Sprintf("%s: %s", row.Error, redact.Text(err.Error()))
	}
	for _, line := range bytes.Split(output, []byte{'\n'}) {
		var receipt struct {
			Result   string `json:"result_path"`
			Incident string `json:"incident_id"`
		}
		if contract.Decode(line, &receipt) == nil && receipt.Result != "" {
			row.Result = receipt.Result
			return row, receipt.Incident
		}
	}
	return row, ""
}

func pythonEnv(repository, root, endpoint string) []string {
	var result []string
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if !strings.HasPrefix(strings.ToUpper(name), "RCAGENT_") {
			result = append(result, item)
		}
	}
	return append(result,
		"PYTHONPATH="+repository, "PYTHON_DOTENV_DISABLED=1",
		"RCAGENT_MCP_PROFILE=business", "RCAGENT_BUSINESS_MCP_URL="+endpoint,
		"RCAGENT_WORKSPACE_ROOT="+filepath.Join(root, "workspace"),
		"RCAGENT_LLM_MODEL="+os.Getenv("RCAGENT_LLM_MODEL"),
		"RCAGENT_LLM_BASE_URL="+os.Getenv("RCAGENT_LLM_BASE_URL"),
		"RCAGENT_LLM_API_KEY="+os.Getenv("RCAGENT_LLM_API_KEY"),
	)
}
