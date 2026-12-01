package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/flyke-org/flyke/cli/internal/pyenv"
	"github.com/flyke-org/flyke/cli/internal/worker"
)

// The worker agent: `flyke worker join|start|leave|systemd-unit`. It is part
// of this binary; the host only needs a Python with the flyke SDK (and the
// packages the workflows import) to run the code.

type agentFlags struct {
	stateDir string
	python   string
	slots    int
}

func (f *agentFlags) register(c *cobra.Command) {
	c.Flags().StringVar(&f.stateDir, "state-dir", worker.DefaultStateDir(), "credential and bundle cache directory (env FLYKE_WORKER_HOME)")
	c.Flags().StringVar(&f.python, "python", "", "Python interpreter that runs the workflow code (env FLYKE_PYTHON; default: found like `flyke run` does)")
	c.Flags().IntVar(&f.slots, "slots", defaultSlots(), "max concurrent work items (env FLYKE_WORKER_SLOTS)")
}

func defaultSlots() int {
	if n, err := strconv.Atoi(os.Getenv("FLYKE_WORKER_SLOTS")); err == nil && n > 0 {
		return n
	}
	return runtime.NumCPU()
}

func agentLogger() *slog.Logger {
	level := slog.LevelInfo
	if g.debug {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

// resolvePython returns the interpreter and the runtime it provides.
func (f *agentFlags) resolvePython() (string, string, error) {
	python := f.python
	if python == "" {
		var err error
		if python, err = pyenv.Find(); err != nil {
			return "", "", err
		}
	}
	rt, err := pyenv.Runtime(python)
	return python, rt, err
}

// runAgent serves work until drained. The first SIGINT/SIGTERM drains, the
// second cancels running work.
func runAgent(st *worker.State, f *agentFlags, python string, ephemeral bool, logger *slog.Logger) int {
	client := worker.NewClient(st.URL, st.Credential)
	a := worker.New(worker.Options{
		Client: client, Name: st.WorkerName, Slots: f.slots, StateDir: f.stateDir, Python: python,
		HeartbeatInterval: time.Duration(st.HeartbeatInterval) * time.Second, Logger: logger,
	})
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		n := 0
		for range sigs {
			if n++; n == 1 {
				a.Drain()
			} else {
				logger.Warn("second interrupt: cancelling running work")
				a.Stop()
			}
		}
	}()
	code := a.Run(context.Background())
	if ephemeral && !a.Revoked() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Deregister(ctx); err != nil {
			logger.Warn("deregistration failed", "err", err)
		}
	}
	return code
}

func newWorkerJoinCmd() *cobra.Command {
	var f agentFlags
	var url, token, name, labels string
	var force, noStart, ephemeral bool
	c := &cobra.Command{
		Use:   "join --url URL --token TOKEN",
		Short: "Register this host as a worker with a join token, then run it",
		Long: `Register this host as a worker with a join token (from ` + "`flyke pools token`" + `), save the
credential in --state-dir, and run the worker agent. The agent is part of this binary;
the host needs a Python with the flyke package (and the packages your workflows import)
to run the code.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			logger := agentLogger()
			if url == "" {
				return errors.New("--url is required (or set FLYKE_URL)")
			}
			lbls, err := worker.ParseLabels(labels)
			if err != nil {
				return err
			}
			python, rt, err := f.resolvePython()
			if err != nil {
				return err
			}
			var st *worker.State
			if !force && !ephemeral {
				if st, err = worker.LoadState(f.stateDir); err != nil {
					return err
				}
			}
			if st != nil && st.URL == url {
				logger.Info(fmt.Sprintf("already registered as %s (use --force to re-register)", st.WorkerName))
			} else {
				if token == "" {
					return exitWith(worker.ExitNotRegistered, "--token is required to join (or set FLYKE_JOIN_TOKEN)")
				}
				st, err = worker.Register(cmd.Context(), worker.JoinOptions{
					URL: url, Token: token, Name: name, Labels: lbls, Slots: f.slots, Runtime: rt, Version: Version,
				})
				if err != nil {
					return fmt.Errorf("registration failed: %w", err)
				}
				if !ephemeral {
					if err := worker.SaveState(f.stateDir, st); err != nil {
						return err
					}
				}
				logger.Info(fmt.Sprintf("registered as %s", st.WorkerName), "labels", st.Labels)
			}
			if noStart {
				return nil
			}
			if ephemeral {
				// Nothing is saved, but bundles still need a home.
				dir, err := os.MkdirTemp("", "flyke-worker-*")
				if err != nil {
					return err
				}
				defer os.RemoveAll(dir)
				if !cmd.Flags().Changed("state-dir") {
					f.stateDir = dir
				}
			}
			if code := runAgent(st, &f, python, ephemeral, logger); code != 0 {
				return exitError{code}
			}
			return nil
		},
	}
	f.register(c)
	c.Flags().StringVar(&url, "url", os.Getenv("FLYKE_URL"), "control plane URL (env FLYKE_URL)")
	c.Flags().StringVar(&token, "token", os.Getenv("FLYKE_JOIN_TOKEN"), "join token flyke_jt_… (env FLYKE_JOIN_TOKEN)")
	c.Flags().StringVar(&name, "name", "", "worker name (default: hostname + suffix)")
	c.Flags().StringVar(&labels, "labels", "", "comma-separated key=value labels")
	c.Flags().BoolVar(&force, "force", false, "register again even if a credential is saved")
	c.Flags().BoolVar(&noStart, "no-start", false, "register only")
	c.Flags().BoolVar(&ephemeral, "ephemeral", false, "do not save the credential; deregister on exit")
	return c
}

func newWorkerStartCmd() *cobra.Command {
	var f agentFlags
	c := &cobra.Command{
		Use:   "start",
		Short: "Run the worker agent with the credential saved by `join`",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := worker.LoadState(f.stateDir)
			if err != nil {
				return err
			}
			if st == nil {
				return exitWith(worker.ExitNotRegistered, "not registered; run `flyke worker join --url … --token …` first")
			}
			python, _, err := f.resolvePython()
			if err != nil {
				return err
			}
			if code := runAgent(st, &f, python, false, agentLogger()); code != 0 {
				return exitError{code}
			}
			return nil
		},
	}
	f.register(c)
	return c
}

func newWorkerLeaveCmd() *cobra.Command {
	var stateDir string
	c := &cobra.Command{
		Use:   "leave",
		Short: "Deregister this host and delete the saved credential",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := worker.LoadState(stateDir)
			if err != nil {
				return err
			}
			if st == nil {
				fmt.Fprintln(os.Stderr, "not registered")
				return nil
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			if err := worker.NewClient(st.URL, st.Credential).Deregister(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "deregistration failed (%v); forgetting the credential anyway\n", err)
			}
			if err := worker.RemoveState(stateDir); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "worker/%s left the cluster\n", st.WorkerName)
			return nil
		},
	}
	c.Flags().StringVar(&stateDir, "state-dir", worker.DefaultStateDir(), "credential and bundle cache directory (env FLYKE_WORKER_HOME)")
	return c
}

func newWorkerSystemdUnitCmd() *cobra.Command {
	o := worker.UnitOptions{}
	c := &cobra.Command{
		Use:   "systemd-unit",
		Short: "Print a systemd unit that runs `flyke worker start` at boot",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if o.Binary, err = filepath.Abs(exe); err != nil {
				return err
			}
			if o.Python == "" {
				// Pin the interpreter found now: the service's environment
				// (no venv activated, another working directory) may differ.
				if p, err := pyenv.Find(); err == nil {
					o.Python = p
				} else {
					fmt.Fprintln(os.Stderr, "warning: no Python with the flyke package found; the unit will look for one at start (pass --python)")
				}
			}
			fmt.Print(worker.SystemdUnit(o))
			return nil
		},
	}
	c.Flags().StringVar(&o.User, "user", "flyke", "system user the worker runs as")
	c.Flags().StringVar(&o.StateDir, "state-dir", "/var/lib/flyke-worker", "the service's credential and bundle cache directory")
	c.Flags().StringVar(&o.StopTimeout, "stop-timeout", "5min", "how long running work may take to finish on stop before it is killed")
	c.Flags().StringVar(&o.Python, "python", os.Getenv("FLYKE_PYTHON"), "Python interpreter the service runs workflow code with (default: the one found now)")
	return c
}

// exitWith prints msg and exits with code (used for the codes systemd acts on).
func exitWith(code int, msg string) error {
	fmt.Fprintln(os.Stderr, newPalette(os.Stderr).red("error:"), msg)
	return exitError{code}
}
