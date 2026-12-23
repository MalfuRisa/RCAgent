// Package engine coordinates admission, investigation, and durable delivery.
package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/intent"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type Options struct {
	Model           llm.Model
	Transports      func() map[mcp.Family]mcp.Transport
	Total           time.Duration
	PythonReference string
	Owner           string
}

type Service struct {
	Config          config.Config
	Memory          *memory.Store
	Owner           string
	PythonReference string
	model           llm.Model
	transports      func() map[mcp.Family]mcp.Transport
	workers, tools  chan struct{}
	total           time.Duration
	dict            intent.Dictionary
}

func New(ctx context.Context, conf config.Config, options Options) (*Service, error) {
	dict, err := intent.LoadDictionary()
	if err != nil {
		return nil, err
	}
	db, err := memory.Open(ctx, filepath.Join(conf.Workspace, "workspace.sqlite3"), false)
	if err != nil {
		return nil, err
	}
	if options.Model == nil {
		options.Model = llm.ConfiguredRouter(conf)
	}
	if options.Transports == nil {
		options.Transports = func() map[mcp.Family]mcp.Transport {
			out := make(map[mcp.Family]mcp.Transport)
			for family, endpoint := range map[mcp.Family]config.Endpoint{mcp.Native: conf.Native, mcp.Business: conf.Business} {
				if endpoint.URL != "" {
					out[family] = mcp.NewClient(endpoint.URL, endpoint.Token, conf.ConnectTimeout, conf.MCPTimeout)
				}
			}
			return out
		}
	}
	if options.Total <= 0 {
		options.Total = 300 * time.Second
	}
	if options.Owner == "" {
		options.Owner = memory.AccessScope(conf.Namespaces, os.Getenv)
	}
	if options.PythonReference == "" {
		options.PythonReference = referenceRoot()
	}
	return &Service{Config: conf, Memory: db, Owner: options.Owner, PythonReference: options.PythonReference, model: options.Model,
		transports: options.Transports, workers: make(chan struct{}, max(1, conf.WorkerSlots)), tools: make(chan struct{}, max(1, conf.ToolSlots)),
		total: options.Total, dict: dict}, nil
}

func referenceRoot() string {
	if root := os.Getenv("RCAGENT_PYTHON_REFERENCE"); root != "" {
		return root
	}
	cwd, _ := os.Getwd()
	exe, _ := os.Executable()
	for _, dir := range []string{cwd, filepath.Dir(exe), filepath.Dir(filepath.Dir(exe))} {
		candidate := filepath.Join(filepath.Dir(dir), "RCAgent-Python")
		if info, err := os.Stat(filepath.Join(candidate, "var")); err == nil && info.IsDir() {
			return candidate
		}
	}
	return ""
}
func (s *Service) Close() error { return s.Memory.Close() }

func (s *Service) Admit(ctx context.Context, input contract.Input) (memory.Admission, error) {
	received := time.Now()
	if _, err := input.Deadline(received); err != nil {
		return memory.Admission{}, err
	}
	admission, err := s.Memory.Admit(ctx, s.Owner, s.Config.Namespaces, input)
	admission.Received = received
	return admission, err
}

var ErrActive = errors.New("该调查有一轮正在运行，请等待完成后再提交。")

// Execute uses the admission lease from the same turn. Output is a fresh
// directory. All archive and SQLite writes complete before it returns.
func (s *Service) Execute(parent context.Context, ad memory.Admission, input contract.Input, output string, notify func(archive.Event)) (res Delivery, err error) {
	if !ad.New {
		if ad.Status == "delivered" {
			err = contract.Decode(ad.Delivery, &res)
			res.Report.DeliveryStatus = "duplicate"
			return res, err
		}
		return res, ErrActive
	}
	persist := context.WithoutCancel(parent)
	finished := false
	defer func() {
		if !finished {
			err = errors.Join(err, s.Memory.Interrupt(persist, ad.Turn))
		}
	}()
	if output == "" {
		output = filepath.Join(s.Config.Workspace, "runs", ad.RunID)
	}
	if err = os.MkdirAll(filepath.Dir(output), 0700); err != nil {
		return res, err
	}
	if err = os.Mkdir(output, 0700); err != nil {
		return res, err
	}
	start := ad.Received
	if start.IsZero() {
		start = time.Now()
	}
	identity := archive.Event{RunID: ad.RunID, IncidentID: ad.IncidentID, MessageID: ad.MessageID}
	a, err := archive.Open(output, identity, archive.NewRedactor(s.Config.Secrets()...), start)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, a.Journal.Close()) }()
	live, stop := context.WithCancelCause(parent)
	defer stop(nil)
	heartbeatDone := make(chan struct{})
	go func() { defer close(heartbeatDone); s.Memory.Keep(live, ad.Turn, stop) }()
	defer func() { stop(nil); <-heartbeatDone }()
	budget := newBudget(live, start, s.total, input)
	defer budget.Close()
	r := &investigation{service: s, archive: a, input: input, admission: ad, started: start, notify: notify,
		evidence: budget.evidence, write: budget.write, export: budget.total, cache: map[string]archive.Source{}}
	if err = r.prepareArchive(budget); err != nil {
		return res, err
	}
	result, saved := r.run()
	r.flights.wait()
	if r.mcp != nil && r.mcpOpened {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(live), 500*time.Millisecond)
		_ = r.mcp.Close(closeCtx)
		cancel()
	}
	res = result
	res.Report.Elapsed = time.Since(r.started).Seconds()
	delivery, err := a.Redact.JSON(res)
	if err != nil {
		return res, err
	}
	mem, err := a.Redact.JSON(saved)
	if err != nil {
		return res, err
	}
	ok, err := s.Memory.Deliver(persist, ad.Turn, delivery, mem, r.memorySummary)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, errors.New("turn lease expired before delivery")
	}
	finished = true
	if expErr := r.persist(&res, saved); expErr != nil {
		r.emit("delivery_export_failed", "system", contract.Object{"error": expErr.Error()})
	}
	err = contract.Decode(delivery, &res)
	return res, err
}

type phaseBudget struct {
	total, evidence, write context.Context
	cancel                 []context.CancelFunc
}

func newBudget(ctx context.Context, start time.Time, total time.Duration, input contract.Input) phaseBudget {
	if deadline, err := input.Deadline(start); err == nil && !deadline.IsZero() {
		total = min(total, time.Until(deadline)+time.Since(start))
	} else if err != nil {
		total = 0
	}
	root, end := context.WithDeadline(ctx, start.Add(total))
	pull, stopPull := context.WithDeadline(root, start.Add(total*2/3))
	write, stopWrite := context.WithDeadline(root, start.Add(total*9/10))
	return phaseBudget{root, pull, write, []context.CancelFunc{stopPull, stopWrite, end}}
}
func (b phaseBudget) Close() {
	for _, cancel := range b.cancel {
		cancel()
	}
}

type investigation struct {
	service                 *Service
	archive                 *archive.Archive
	input                   contract.Input
	admission               memory.Admission
	started                 time.Time
	notify                  func(archive.Event)
	evidence, write, export context.Context
	mcp                     *mcp.Run
	card                    intent.Card
	scope                   memory.Scope
	prior                   intent.Prior
	stack                   *llm.Stack
	tier                    llm.Tier
	result                  Assessment
	limits                  []string
	memorySummary           []byte
	mu                      sync.Mutex
	counts                  Counts
	runtime                 contract.Object
	usage                   []ModelUsage
	tasks                   []TaskResult
	cache                   map[string]archive.Source
	recovered               map[recoveryQuery]archive.Source
	flights                 *queryCoordinator
	readFacts               []VerifiedFact
	calculations            map[string]archive.CalcResult
	calcOrder               []string
	calcBlockReason         string
	workerCancels           map[string]context.CancelFunc
	mcpMu                   sync.Mutex
	mcpOpened               bool
	mcpOpenErr              error
	contextRecoveries       atomic.Int32
	contextExhausted        atomic.Bool
	plannerContextStopped   bool
}
