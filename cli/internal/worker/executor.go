package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// execMsg is one line of the executor protocol (see flyke/_internal/executor.py).
// That protocol is private to this agent and the Python SDK; the control plane
// never sees it. Only flyke.worker.v1 is a contract between components.
type execMsg struct {
	Op string `json:"op"`
	ID string `json:"id,omitempty"`

	// run
	Root       string          `json:"root,omitempty"`
	Worker     string          `json:"worker,omitempty"`
	Assignment json.RawMessage `json:"assignment,omitempty"`

	// hello
	Runtime  string `json:"runtime,omitempty"`
	Version  string `json:"version,omitempty"`
	Protocol int    `json:"protocol,omitempty"`

	// log
	Level   string `json:"level,omitempty"`
	Message string `json:"message,omitempty"`
	Fields  string `json:"fields,omitempty"`
	Stream  string `json:"stream,omitempty"`

	// secret (request: key; reply: found, value, sensitive, error)
	Req       string `json:"req,omitempty"`
	Key       string `json:"key,omitempty"`
	Found     bool   `json:"found,omitempty"`
	Value     string `json:"value,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
	Error     string `json:"error,omitempty"`

	// done
	Commands  []json.RawMessage `json:"commands,omitempty"`
	Result    *string           `json:"result,omitempty"`
	Failure   json.RawMessage   `json:"failure,omitempty"`
	Cancelled bool              `json:"cancelled,omitempty"`
}

// execResult is the outcome of one item. crash is set when the executor
// process died before reporting it.
type execResult struct {
	commands  []json.RawMessage
	result    *string
	failure   json.RawMessage
	cancelled bool
	crash     error
}

// execHandler receives the executor's requests for running items.
type execHandler interface {
	execLog(id string, m *execMsg)
	execSecret(e *executor, id, req, key string)
}

// executor is one `python -m flyke exec` process. Items run concurrently in
// its threads; when it dies, every item it was running fails with crash set.
type executor struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex
	handler execHandler
	logger  *slog.Logger
	runtime string

	mu      sync.Mutex
	pending map[string]chan execResult
	exited  bool
	done    chan struct{} // closed once the process has exited
	waitErr error
}

const executorReadyTimeout = 60 * time.Second

func startExecutor(python string, output io.Writer, h execHandler, logger *slog.Logger) (*executor, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(python, "-m", "flyke", "exec", "--fd", "3")
	cmd.ExtraFiles = []*os.File{w}
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	cmd.Stdout, cmd.Stderr = output, output
	cmd.WaitDelay = 2 * time.Second // processes user code started may hold the output open
	stdin, err := cmd.StdinPipe()
	if err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, fmt.Errorf("start %s -m flyke exec: %w", python, err)
	}
	w.Close() // the child holds the write end
	e := &executor{cmd: cmd, stdin: stdin, handler: h, logger: logger,
		pending: map[string]chan execResult{}, done: make(chan struct{})}

	rd := bufio.NewReaderSize(r, 1<<16)
	hello := make(chan *execMsg, 1)
	go func() {
		defer r.Close()
		first := true
		for {
			line, err := rd.ReadBytes('\n')
			if len(line) > 0 {
				var m execMsg
				if jerr := json.Unmarshal(line, &m); jerr != nil {
					logger.Warn("invalid message from the Python executor", "err", jerr)
				} else if first && m.Op == "hello" {
					first = false
					hello <- &m
				} else {
					e.dispatch(&m)
				}
			}
			if err != nil {
				break
			}
		}
		e.waitErr = cmd.Wait()
		e.mu.Lock()
		e.exited = true
		pending := e.pending
		e.pending = map[string]chan execResult{}
		e.mu.Unlock()
		crash := fmt.Errorf("the Python executor exited unexpectedly (%v)", e.waitErr)
		for _, ch := range pending {
			ch <- execResult{crash: crash}
		}
		close(e.done)
	}()

	select {
	case m := <-hello:
		e.runtime = m.Runtime
		logger.Debug("python executor ready", "python", python, "pid", cmd.Process.Pid, "runtime", m.Runtime, "sdk", m.Version)
		return e, nil
	case <-e.done:
		return nil, fmt.Errorf("%s -m flyke exec exited before it was ready (%v); is a recent `flyke` package installed?", python, e.waitErr)
	case <-time.After(executorReadyTimeout):
		e.Kill()
		return nil, fmt.Errorf("%s -m flyke exec did not start within %s", python, executorReadyTimeout)
	}
}

func (e *executor) dispatch(m *execMsg) {
	switch m.Op {
	case "log":
		e.handler.execLog(m.ID, m)
	case "secret":
		go e.handler.execSecret(e, m.ID, m.Req, m.Key)
	case "done":
		e.mu.Lock()
		ch := e.pending[m.ID]
		delete(e.pending, m.ID)
		e.mu.Unlock()
		if ch != nil {
			ch <- execResult{commands: m.Commands, result: m.Result, failure: m.Failure, cancelled: m.Cancelled}
		}
	default:
		e.logger.Debug("unexpected message from the Python executor", "op", m.Op)
	}
}

func (e *executor) send(m *execMsg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	_, err = e.stdin.Write(append(b, '\n'))
	return err
}

// Run starts an item. The result arrives on the returned channel exactly once.
func (e *executor) Run(id, root, worker string, assignment json.RawMessage) (<-chan execResult, error) {
	ch := make(chan execResult, 1)
	e.mu.Lock()
	if e.exited {
		e.mu.Unlock()
		return nil, errors.New("the Python executor has exited")
	}
	e.pending[id] = ch
	e.mu.Unlock()
	if err := e.send(&execMsg{Op: "run", ID: id, Root: root, Worker: worker, Assignment: assignment}); err != nil {
		e.mu.Lock()
		delete(e.pending, id)
		e.mu.Unlock()
		return nil, fmt.Errorf("send work to the Python executor: %w", err)
	}
	return ch, nil
}

func (e *executor) Cancel(id string) { _ = e.send(&execMsg{Op: "cancel", ID: id}) }

func (e *executor) ReplySecret(req string, found bool, value string, sensitive bool, errMsg string) {
	_ = e.send(&execMsg{Op: "secret", Req: req, Found: found, Value: value, Sensitive: sensitive, Error: errMsg})
}

// Alive reports whether the process is still running.
func (e *executor) Alive() bool {
	select {
	case <-e.done:
		return false
	default:
		return true
	}
}

// Close asks the executor to exit (it stops at once: call it when no item
// runs), and kills it after grace.
func (e *executor) Close(grace time.Duration) {
	e.writeMu.Lock()
	_ = e.stdin.Close()
	e.writeMu.Unlock()
	select {
	case <-e.done:
	case <-time.After(grace):
		e.Kill()
		<-e.done
	}
}

func (e *executor) Kill() {
	if e.cmd.Process != nil {
		_ = e.cmd.Process.Kill()
	}
}
