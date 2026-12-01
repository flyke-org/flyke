// Package worker is the Flyke worker agent built into the flyke binary
// (`flyke worker join`): it registers with a control plane, heartbeats,
// long-polls for work, fetches code bundles, ships logs, reads secrets, and
// runs each item of work in a Python executor process (`python -m flyke exec`).
//
// It is the reference implementation of the public worker protocol
// (flyke.worker.v1, api/proto/flyke/worker/v1/worker.proto), not a privileged
// part of the control plane: it talks to the control plane only through the
// generated client below, exactly as a third-party worker would. Do not give it
// shortcuts (shared packages, private endpoints) that other workers could not
// use. Workers for other languages or platforms implement the same protocol;
// see docs/protocol.md, "Writing your own worker".
package worker

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"

	workerv1 "github.com/flyke-org/flyke/api/gen/flyke/worker/v1"
	"github.com/flyke-org/flyke/api/gen/flyke/worker/v1/workerv1connect"
)

// ProtocolVersion is the flyke.worker.v1 protocol version sent on Register.
const ProtocolVersion = "v1"

const defaultCallTimeout = 15 * time.Second

// Client is a flyke.worker.v1 client authenticated with a worker credential.
type Client struct {
	rpc workerv1connect.WorkerServiceClient
}

// NewClient returns a client for the control plane at url. credential may be
// empty for Register.
func NewClient(url, credential string) *Client {
	auth := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if credential != "" {
				req.Header().Set("Authorization", "Bearer "+credential)
			}
			if _, ok := ctx.Deadline(); !ok {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
				defer cancel()
			}
			return next(ctx, req)
		}
	})
	return &Client{rpc: workerv1connect.NewWorkerServiceClient(http.DefaultClient,
		strings.TrimRight(url, "/"), connect.WithInterceptors(auth))}
}

// Unauthenticated reports whether the control plane rejected the credential
// (the worker was removed with `flyke workers rm`).
func Unauthenticated(err error) bool { return connect.CodeOf(err) == connect.CodeUnauthenticated }

// stale: the lease is no longer valid; the control plane has moved on.
func stale(err error) bool {
	c := connect.CodeOf(err)
	return c == connect.CodeFailedPrecondition || c == connect.CodeNotFound
}

func retryable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeInternal,
		connect.CodeUnknown, connect.CodeResourceExhausted, connect.CodeAborted:
		return true
	}
	return false
}

// reliably retries transient errors: reports must not be lost. It returns
// (nil, nil) when the lease is stale.
func reliably[T any](ctx context.Context, attempts int, call func(context.Context) (*T, error)) (*T, error) {
	delay := 200 * time.Millisecond
	for i := 0; ; i++ {
		resp, err := call(ctx)
		if err == nil {
			return resp, nil
		}
		if stale(err) {
			return nil, nil
		}
		if !retryable(err) || i == attempts-1 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func unwrap[T any](r *connect.Response[T], err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return r.Msg, nil
}

func (c *Client) Register(ctx context.Context, req *workerv1.RegisterRequest) (*workerv1.RegisterResponse, error) {
	return unwrap(c.rpc.Register(ctx, connect.NewRequest(req)))
}

func (c *Client) Deregister(ctx context.Context) error {
	_, err := c.rpc.Deregister(ctx, connect.NewRequest(&workerv1.DeregisterRequest{}))
	return err
}

func (c *Client) Heartbeat(ctx context.Context, free int, leases []string) (*workerv1.HeartbeatResponse, error) {
	return unwrap(c.rpc.Heartbeat(ctx, connect.NewRequest(&workerv1.HeartbeatRequest{
		FreeSlots: int32(free), ActiveLeases: leases,
	})))
}

func (c *Client) Poll(ctx context.Context, maxItems, waitSeconds int) ([]*workerv1.Assignment, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(waitSeconds+15)*time.Second)
	defer cancel()
	resp, err := unwrap(c.rpc.Poll(ctx, connect.NewRequest(&workerv1.PollRequest{
		MaxItems: int32(maxItems), WaitSeconds: int32(waitSeconds),
	})))
	if err != nil {
		return nil, err
	}
	return resp.Assignments, nil
}

// Ack reports whether the task may run (false: the control plane moved on).
func (c *Client) Ack(ctx context.Context, lease string) (bool, error) {
	resp, err := reliably(ctx, 4, func(ctx context.Context) (*workerv1.AckTaskResponse, error) {
		return unwrap(c.rpc.AckTask(ctx, connect.NewRequest(&workerv1.AckTaskRequest{LeaseId: lease})))
	})
	return resp != nil && resp.Proceed, err
}

func (c *Client) CompleteTask(ctx context.Context, lease string, result []byte) error {
	_, err := reliably(ctx, 8, func(ctx context.Context) (*workerv1.CompleteTaskResponse, error) {
		return unwrap(c.rpc.CompleteTask(ctx, connect.NewRequest(&workerv1.CompleteTaskRequest{
			LeaseId: lease, Result: jsonPayload(result),
		})))
	})
	return err
}

func (c *Client) FailTask(ctx context.Context, lease string, f *workerv1.Failure) error {
	_, err := reliably(ctx, 8, func(ctx context.Context) (*workerv1.FailTaskResponse, error) {
		return unwrap(c.rpc.FailTask(ctx, connect.NewRequest(&workerv1.FailTaskRequest{LeaseId: lease, Failure: f})))
	})
	return err
}

func (c *Client) CompleteStep(ctx context.Context, lease string, cmds []*workerv1.Command) error {
	_, err := reliably(ctx, 8, func(ctx context.Context) (*workerv1.CompleteStepResponse, error) {
		return unwrap(c.rpc.CompleteStep(ctx, connect.NewRequest(&workerv1.CompleteStepRequest{LeaseId: lease, Commands: cmds})))
	})
	return err
}

func (c *Client) FailStep(ctx context.Context, lease string, f *workerv1.Failure) error {
	_, err := reliably(ctx, 8, func(ctx context.Context) (*workerv1.FailStepResponse, error) {
		return unwrap(c.rpc.FailStep(ctx, connect.NewRequest(&workerv1.FailStepRequest{LeaseId: lease, Failure: f})))
	})
	return err
}

func (c *Client) PushLogs(ctx context.Context, records []*workerv1.LogRecord) error {
	_, err := c.rpc.PushLogs(ctx, connect.NewRequest(&workerv1.PushLogsRequest{Records: records}))
	return err
}

func (c *Client) FetchBundle(ctx context.Context, digest string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := unwrap(c.rpc.FetchBundle(ctx, connect.NewRequest(&workerv1.FetchBundleRequest{Digest: digest})))
	if err != nil {
		return nil, err
	}
	return resp.Data, nil
}

// ErrNoSecret is returned by GetSecret when no secret with that key is visible.
var ErrNoSecret = errors.New("secret not found")

// GetSecret reads a secret for the task holding lease.
func (c *Client) GetSecret(ctx context.Context, lease, key string) (*workerv1.GetSecretResponse, error) {
	resp, err := unwrap(c.rpc.GetSecret(ctx, connect.NewRequest(&workerv1.GetSecretRequest{LeaseId: lease, Key: key})))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, ErrNoSecret
	}
	return resp, err
}

const payloadEncoding = "json/plain"

func jsonPayload(b []byte) *workerv1.Payload {
	return &workerv1.Payload{Encoding: payloadEncoding, Data: b}
}
