package worker

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// State is the saved registration, <state-dir>/credentials.json (mode 0600).
// The format is the one the Python flyke-worker used, so a host registered
// with it can switch to `flyke worker start` without joining again.
type State struct {
	URL               string            `json:"url"`
	WorkerName        string            `json:"worker_name"`
	Credential        string            `json:"credential"`
	Labels            map[string]string `json:"labels"`
	HeartbeatInterval int               `json:"heartbeat_interval"`
}

// DefaultStateDir is $FLYKE_WORKER_HOME, else ~/.flyke-worker.
func DefaultStateDir() string {
	if d := os.Getenv("FLYKE_WORKER_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".flyke-worker"
	}
	return filepath.Join(home, ".flyke-worker")
}

func statePath(dir string) string { return filepath.Join(dir, "credentials.json") }

// LoadState returns the saved registration, or nil if there is none.
func LoadState(dir string) (*State, error) {
	b, err := os.ReadFile(statePath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveState writes the registration, readable by its owner only.
func SaveState(dir string, s *State) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := statePath(dir)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(p, 0o600) // an older file may have looser permissions
	}
	return err
}

// RemoveState forgets the registration.
func RemoveState(dir string) error {
	err := os.Remove(statePath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
