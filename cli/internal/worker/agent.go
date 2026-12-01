package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	workerv1 "github.com/flyke-org/flyke/api/gen/flyke/worker/v1"
)

// Exit codes of `flyke worker join|start`, used by the systemd unit.
const (
	ExitOK            = 0
	ExitNotRegistered = 2
	ExitRevoked       = 3
)

// Options configure an Agent.
type Options struct {
	Client *Client
	// Name is the worker name the control plane gave at registration.
	Name string
	// Slots is how many items run at once.
	Slots int
	// StateDir holds the bundle cache (<StateDir>/bundles).
	StateDir string
	// Python runs the workflow code (`python -m flyke exec`).
	Python string
	// HeartbeatInterval defaults to 5s; PollWait (seconds) to 20.
	HeartbeatInterval time.Duration
	PollWait          int
	// Logger receives the agent's own logs (default: discard).
	Logger *slog.Logger
	// Output receives what the Python executor prints outside of tasks
	// (default: os.Stderr). Task output is captured and shipped as logs.
	Output io.Writer
	// StopGrace is how long cancelled work may take to stop before the
	// executor is killed (default 5s).
	StopGrace time.Duration
}

// Agent is the worker agent (≈ kubelet): it heartbeats, long-polls for work,
// runs each item in the Python executor and reports facts back.
type Agent struct {
	o       Options
	client  *Client
	logger  *slog.Logger
	bundles *bundleCache
	logs    *logShipper

	mu     sync.Mutex
	active map[string]*execution
	exec   *executor

	pollCtx    context.Context
	cancelPoll context.CancelFunc
	draining   chan struct{}
	drainOnce  sync.Once
	stopping   chan struct{}
	stopOnce   sync.Once
	revoked    atomic.Bool
	slotFreed  chan struct{}
	jobs       sync.WaitGroup
}

type execution struct {
	a         *workerv1.Assignment
	attempt   int32
	redact    *redactor
	cancelled atomic.Bool

	mu   sync.Mutex
	exec *executor
}

func (ex *execution) label() string {
	if t := ex.a.GetTask(); t != nil {
		return t.Name
	}
	return "step"
}

// New returns an agent; call Run to start it.
func New(o Options) *Agent {
	if o.Slots <= 0 {
		o.Slots = 1
	}
	if o.HeartbeatInterval <= 0 {
		o.HeartbeatInterval = 5 * time.Second
	}
	if o.PollWait <= 0 {
		o.PollWait = 20
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Output == nil {
		o.Output = os.Stderr
	}
	if o.StopGrace <= 0 {
		o.StopGrace = 5 * time.Second
	}
	a := &Agent{
		o: o, client: o.Client, logger: o.Logger,
		active:    map[string]*execution{},
		draining:  make(chan struct{}),
		stopping:  make(chan struct{}),
		slotFreed: make(chan struct{}, 1),
	}
	a.pollCtx, a.cancelPoll = context.WithCancel(context.Background())
	a.bundles = newBundleCache(filepath.Join(o.StateDir, "bundles"), o.Client.FetchBundle)
	a.logs = newLogShipper(o.Client.PushLogs, o.Logger)
	return a
}

// Revoked reports whether the control plane rejected the credential.
func (a *Agent) Revoked() bool { return a.revoked.Load() }

// Run serves work until the agent is drained (Drain, the control plane's
// drain flag, or ctx cancelled) or stopped, and returns the exit code:
// ExitOK, or ExitRevoked when the credential was rejected.
func (a *Agent) Run(ctx context.Context) int {
	a.logger.Info(fmt.Sprintf("worker %s ready (%d slots)", a.o.Name, a.o.Slots), "python", a.o.Python)
	bg, cancelBg := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); a.logs.Run(bg) }()
	go func() { defer loops.Done(); a.heartbeatLoop(bg) }()
	go func() {
		select {
		case <-ctx.Done():
			a.Drain()
		case <-bg.Done():
		}
	}()

	a.pollLoop()
	if n := a.activeCount(); n > 0 {
		a.logger.Info(fmt.Sprintf("draining: waiting for %d running item(s)", n))
	}
	a.jobs.Wait()

	cancelBg()
	loops.Wait()
	a.mu.Lock()
	e := a.exec
	a.exec = nil
	a.mu.Unlock()
	if e != nil {
		e.Close(a.o.StopGrace)
	}
	if a.revoked.Load() {
		return ExitRevoked
	}
	return ExitOK
}

// Drain stops polling (an in-flight long-poll is abandoned) and lets running
// work finish; Run then returns.
func (a *Agent) Drain() {
	a.drainOnce.Do(func() {
		close(a.draining)
		a.cancelPoll()
		a.logger.Info("drain requested: finishing running work, accepting nothing new")
	})
}

// Stop drains and cancels running work. Work that does not stop within
// StopGrace is killed with the executor process.
func (a *Agent) Stop() {
	a.Drain()
	a.stopOnce.Do(func() {
		close(a.stopping)
		a.mu.Lock()
		running := make([]*execution, 0, len(a.active))
		for _, ex := range a.active {
			running = append(running, ex)
		}
		a.mu.Unlock()
		if len(running) > 0 {
			a.logger.Warn(fmt.Sprintf("cancelling %d running item(s)", len(running)))
		}
		for _, ex := range running {
			a.cancel(ex)
		}
		go func() {
			time.Sleep(a.o.StopGrace)
			a.mu.Lock()
			e := a.exec
			a.mu.Unlock()
			if e != nil && a.activeCount() > 0 {
				a.logger.Warn("running work did not stop in time; killing the Python executor")
				e.Kill()
			}
		}()
	})
}

func (a *Agent) revoke() {
	if a.revoked.CompareAndSwap(false, true) {
		a.logger.Error("worker credential rejected (worker removed from the control plane?); exiting")
	}
	a.Stop()
}

func (a *Agent) isDraining() bool {
	select {
	case <-a.draining:
		return true
	default:
		return false
	}
}

func (a *Agent) activeCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.active)
}

// ---------------------------------------------------------------- loops ----

func (a *Agent) heartbeatLoop(ctx context.Context) {
	for {
		a.mu.Lock()
		free := a.o.Slots - len(a.active)
		leases := make([]string, 0, len(a.active))
		for id := range a.active {
			leases = append(leases, id)
		}
		a.mu.Unlock()
		resp, err := a.client.Heartbeat(ctx, free, leases)
		switch {
		case err != nil && Unauthenticated(err):
			a.revoke()
			return
		case err != nil:
			if ctx.Err() == nil {
				a.logger.Warn("heartbeat failed", "err", err)
			}
		default:
			for _, lease := range resp.CancelLeases {
				a.mu.Lock()
				ex := a.active[lease]
				a.mu.Unlock()
				if ex != nil {
					a.logger.Info(fmt.Sprintf("cancelling %s (lease %s) at the control plane's request", ex.label(), lease))
					a.cancel(ex)
				}
			}
			if resp.Drain {
				a.Drain()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.o.HeartbeatInterval):
		}
	}
}

func (a *Agent) pollLoop() {
	backoff := 500 * time.Millisecond
	for !a.isDraining() {
		free := a.o.Slots - a.activeCount()
		if free <= 0 {
			select {
			case <-a.slotFreed:
			case <-a.draining:
			}
			continue
		}
		assignments, err := a.client.Poll(a.pollCtx, free, a.o.PollWait)
		if err != nil {
			if a.pollCtx.Err() != nil {
				return
			}
			if Unauthenticated(err) {
				a.revoke()
				return
			}
			a.logger.Warn(fmt.Sprintf("poll failed: %v (retrying in %s)", err, backoff))
			select {
			case <-a.draining:
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 10*time.Second)
			continue
		}
		backoff = 500 * time.Millisecond
		for _, asg := range assignments {
			ex := &execution{a: asg, attempt: 1, redact: &redactor{}}
			if t := asg.GetTask(); t != nil && t.Attempt > 0 {
				ex.attempt = t.Attempt
			}
			a.mu.Lock()
			a.active[asg.LeaseId] = ex
			a.mu.Unlock()
			a.jobs.Add(1)
			go a.handle(ex)
		}
	}
}

// ------------------------------------------------------------ execution ----

func (a *Agent) handle(ex *execution) {
	lease := ex.a.LeaseId
	defer func() {
		if r := recover(); r != nil {
			a.logger.Error("unexpected error while handling a lease", "lease", lease, "panic", r)
		}
		a.mu.Lock()
		delete(a.active, lease)
		a.mu.Unlock()
		select {
		case a.slotFreed <- struct{}{}:
		default:
		}
		a.jobs.Done()
	}()
	var err error
	if ex.a.GetStep() != nil {
		err = a.runStep(ex)
	} else {
		err = a.runTask(ex)
	}
	if err != nil {
		a.logger.Error("unexpected error while handling a lease", "lease", lease, "err", err)
	}
}

func (a *Agent) root(ctx context.Context, asg *workerv1.Assignment) (string, error) {
	src := asg.GetSource()
	if d := src.GetBundleDigest(); d != "" {
		return a.bundles.Path(ctx, d)
	}
	if r := src.GetLocalRoot(); r != "" {
		return r, nil
	}
	return "", errors.New("the assignment has no code source (neither a bundle nor a local root)")
}

func (a *Agent) runStep(ex *execution) error {
	ctx := context.Background()
	lease := ex.a.LeaseId
	res := a.execute(ctx, ex)
	a.logs.Flush(ctx) // logs land before the outcome they explain
	a.logs.Forget(ex.a.WorkId, ex.attempt)
	switch {
	case res.crash != nil:
		return a.client.FailStep(ctx, lease, agentFailure(res.crash))
	case res.cancelled:
		return nil
	case len(res.failure) > 0:
		return a.client.FailStep(ctx, lease, decodeFailure(res.failure))
	}
	cmds := make([]*workerv1.Command, 0, len(res.commands))
	for _, raw := range res.commands {
		var c workerv1.Command
		if err := protojson.Unmarshal(raw, &c); err != nil {
			return a.client.FailStep(ctx, lease, agentFailure(fmt.Errorf("invalid command from the SDK: %w", err)))
		}
		cmds = append(cmds, &c)
	}
	return a.client.CompleteStep(ctx, lease, cmds)
}

func (a *Agent) runTask(ex *execution) error {
	ctx := context.Background()
	lease := ex.a.LeaseId
	proceed, err := a.client.Ack(ctx, lease)
	if err != nil {
		return fmt.Errorf("ack: %w", err)
	}
	if !proceed {
		a.logger.Info(fmt.Sprintf("lease %s no longer valid; skipping %s", lease, ex.label()))
		return nil
	}
	res := a.execute(ctx, ex)
	a.logs.Flush(ctx)
	a.logs.Forget(ex.a.WorkId, ex.attempt)
	if ex.cancelled.Load() || res.cancelled {
		return nil // the control plane already moved on
	}
	var f *workerv1.Failure
	switch {
	case res.crash != nil:
		f = agentFailure(res.crash)
	case len(res.failure) > 0:
		f = decodeFailure(res.failure)
	case res.result == nil:
		f = agentFailure(errors.New("the Python executor reported no result"))
	}
	if f != nil {
		f.Message, f.Stack = ex.redact.Redact(f.Message), ex.redact.Redact(f.Stack)
		return a.client.FailTask(ctx, lease, f)
	}
	return a.client.CompleteTask(ctx, lease, []byte(*res.result))
}

// execute resolves the code and runs the item in the executor.
func (a *Agent) execute(ctx context.Context, ex *execution) execResult {
	root, err := a.root(ctx, ex.a)
	if err != nil {
		return execResult{crash: err}
	}
	e, err := a.executor()
	if err != nil {
		return execResult{crash: err}
	}
	payload, err := protojson.Marshal(ex.a)
	if err != nil {
		return execResult{crash: err}
	}
	ex.mu.Lock()
	ex.exec = e
	ex.mu.Unlock()
	ch, err := e.Run(ex.a.LeaseId, root, a.o.Name, payload)
	if err != nil {
		return execResult{crash: err}
	}
	if ex.cancelled.Load() {
		e.Cancel(ex.a.LeaseId)
	}
	return <-ch
}

// executor returns the running Python executor, starting one if there is
// none or the previous one died.
func (a *Agent) executor() (*executor, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.exec != nil && a.exec.Alive() {
		return a.exec, nil
	}
	select {
	case <-a.stopping:
		return nil, errors.New("the worker is stopping")
	default:
	}
	if a.exec != nil {
		a.logger.Warn("the Python executor exited; starting a new one", "err", a.exec.waitErr)
	}
	e, err := startExecutor(a.o.Python, a.o.Output, a, a.logger)
	if err != nil {
		return nil, err
	}
	a.exec = e
	return e, nil
}

func (a *Agent) cancel(ex *execution) {
	ex.cancelled.Store(true)
	ex.mu.Lock()
	e := ex.exec
	ex.mu.Unlock()
	if e != nil {
		e.Cancel(ex.a.LeaseId)
	}
}

func (a *Agent) lookup(id string) *execution {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active[id]
}

// execLog implements execHandler.
func (a *Agent) execLog(id string, m *execMsg) {
	ex := a.lookup(id)
	if ex == nil {
		return
	}
	a.logs.Add(ex.a.RunId, ex.a.WorkId, ex.attempt, m.Level, m.Message, m.Fields, m.Stream, ex.redact)
}

// execSecret implements execHandler: reads a secret with the task's lease.
func (a *Agent) execSecret(e *executor, id, req, key string) {
	ex := a.lookup(id)
	if ex == nil {
		e.ReplySecret(req, false, "", false, "the task is no longer running")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	resp, err := a.client.GetSecret(ctx, id, key)
	switch {
	case errors.Is(err, ErrNoSecret):
		e.ReplySecret(req, false, "", false, "")
	case err != nil:
		e.ReplySecret(req, false, "", false, err.Error())
	default:
		if resp.Sensitive {
			ex.redact.Add(resp.Value)
		}
		e.ReplySecret(req, true, resp.Value, resp.Sensitive, "")
	}
}

// agentFailure reports an error of the agent itself (bundle, executor) as a
// RuntimeError, so retry policies treat it like any other exception.
func agentFailure(err error) *workerv1.Failure {
	return &workerv1.Failure{
		Type:    "builtins.RuntimeError",
		Mro:     []string{"builtins.RuntimeError", "builtins.Exception"},
		Message: err.Error(),
	}
}

func decodeFailure(raw json.RawMessage) *workerv1.Failure {
	var f workerv1.Failure
	if err := protojson.Unmarshal(raw, &f); err != nil {
		return agentFailure(fmt.Errorf("invalid failure from the SDK: %w", err))
	}
	return &f
}
