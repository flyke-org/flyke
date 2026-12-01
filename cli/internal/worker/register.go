package worker

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"

	workerv1 "github.com/flyke-org/flyke/api/gen/flyke/worker/v1"
)

// JoinOptions describe a registration.
type JoinOptions struct {
	URL, Token, Name string
	Labels           map[string]string
	Slots            int
	// Runtime is the Python runtime the worker advertises (python/3.12).
	Runtime string
	// Version is the flyke binary's version.
	Version string
}

// Register exchanges a join token for a worker credential.
func Register(ctx context.Context, o JoinOptions) (*State, error) {
	hostname, _ := os.Hostname()
	resp, err := NewClient(o.URL, "").Register(ctx, &workerv1.RegisterRequest{
		JoinToken:       o.Token,
		Hostname:        hostname,
		Name:            o.Name,
		Labels:          o.Labels,
		Runtimes:        []string{o.Runtime},
		ProtocolVersion: ProtocolVersion,
		AgentVersion:    fmt.Sprintf("flyke/%s (%s; go)", o.Version, runtime.GOOS),
		Capacity: &workerv1.Capacity{
			Slots:     int32(o.Slots),
			Resources: &workerv1.Resources{Cpu: float64(runtime.NumCPU()), MemoryBytes: memoryBytes()},
		},
	})
	if err != nil {
		return nil, err
	}
	hb := int(resp.HeartbeatIntervalSeconds)
	if hb <= 0 {
		hb = 5
	}
	return &State{
		URL: o.URL, WorkerName: resp.WorkerName, Credential: resp.Credential,
		Labels: resp.Labels, HeartbeatInterval: hb,
	}, nil
}

// ParseLabels parses "k=v,k2=v2".
func ParseLabels(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid label %q; expected key=value", part)
		}
		out[k] = v
	}
	return out, nil
}
