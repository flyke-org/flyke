// Package pyenv locates the Python interpreter that runs workflow code.
//
// The CLI and the worker agent are Go; only the user's code (and the flyke SDK
// it imports) needs Python. An interpreter qualifies when it can import the
// SDK, including the executor the worker agent drives (`python -m flyke exec`).
package pyenv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// probe imports the SDK's executor (so the SDK is recent enough for the
// worker agent) and prints the runtime the worker advertises, e.g. python/3.12.
const probe = "import flyke._internal.executor; from flyke.runtime import RUNTIME; print(RUNTIME)"

// ErrNotFound is returned by Find when no candidate has the flyke SDK.
var ErrNotFound = errors.New("no Python interpreter with the `flyke` package installed was found; " +
	"run `pip install flyke` in your project's environment (or `uv sync` in the repository), " +
	"activate it, or set FLYKE_PYTHON")

// Candidates lists the interpreters to try, in order: $FLYKE_PYTHON,
// $VIRTUAL_ENV, the Python next to this binary (a pip-installed flyke), a
// .venv in each hint directory or any parent, then python3 and python.
func Candidates(hints ...string) []string {
	var out []string
	if p := os.Getenv("FLYKE_PYTHON"); p != "" {
		out = append(out, p)
	}
	if venv := os.Getenv("VIRTUAL_ENV"); venv != "" {
		out = append(out, filepath.Join(venv, "bin", "python"))
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		out = append(out, filepath.Join(dir, "python"), filepath.Join(dir, "python3"))
	}
	cwd, _ := os.Getwd()
	for _, start := range append(hints, cwd) {
		dir, _ := filepath.Abs(start)
		for {
			out = append(out, filepath.Join(dir, ".venv", "bin", "python"))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return append(out, "python3", "python")
}

// Find returns the first candidate (see Candidates) that has the flyke SDK.
func Find(hints ...string) (string, error) {
	seen := map[string]bool{}
	for _, c := range Candidates(hints...) {
		if seen[c] {
			continue
		}
		seen[c] = true
		path, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		if _, err := Runtime(path); err == nil {
			return absPath(path), nil
		}
	}
	return "", ErrNotFound
}

// Runtime checks that python can run workflow code for the worker agent and
// returns its runtime name (python/<major>.<minor>).
func Runtime(python string) (string, error) {
	cmd := exec.Command(python, "-c", probe)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		return "", fmt.Errorf("%s cannot run flyke workflows (%v: %s); install or upgrade the `flyke` package in that environment", python, err, msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// absPath keeps the path the interpreter was found under (a venv's
// bin/python symlink must not be resolved: it is what activates the venv).
func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}
