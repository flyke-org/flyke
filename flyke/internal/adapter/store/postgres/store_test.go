package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/flyke-org/flyke/flyke/internal/adapter/store/postgres"
	"github.com/flyke-org/flyke/flyke/internal/adapter/store/postgres/pgtest"
	"github.com/flyke-org/flyke/flyke/internal/app/ports"
	"github.com/flyke-org/flyke/flyke/internal/domain/run"
	"github.com/flyke-org/flyke/flyke/internal/domain/secret"
	"github.com/flyke-org/flyke/flyke/internal/domain/tenant"
)

func open(t *testing.T) (string, ports.Store) {
	t.Helper()
	url := pgtest.Require(t)
	s, err := postgres.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return url, s
}

// Opening an existing database applies the schema again without harm and
// keeps the data.
func TestOpenIsIdempotent(t *testing.T) {
	url, s := open(t)
	ctx := t.Context()
	if err := s.Tx(ctx, func(r ports.Repos) error {
		return r.Namespaces().Create(ctx, tenant.Namespace{Name: "team-a", CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	s2, err := postgres.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.Read(ctx, func(r ports.Repos) error {
		list, err := r.Namespaces().List(ctx)
		if err == nil && len(list) != 2 {
			t.Errorf("namespaces after reopen: %+v (want default and team-a)", list)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A duplicate key reports ErrAlreadyExists and leaves the transaction usable:
// a failed statement would abort a PostgreSQL transaction.
func TestDuplicateKeyKeepsTransactionUsable(t *testing.T) {
	_, s := open(t)
	ctx := t.Context()
	sec := secret.Secret{ID: "s1", Namespace: "default", Key: "k", Value: "v", Sensitive: true, Type: "variable",
		CreatedAt: time.Now(), UpdatedAt: time.Now()}
	err := s.Tx(ctx, func(r ports.Repos) error {
		if err := r.Secrets().Create(ctx, sec); err != nil {
			return err
		}
		if err := r.Secrets().Create(ctx, sec); !errors.Is(err, ports.ErrAlreadyExists) {
			t.Errorf("second create: %v, want ErrAlreadyExists", err)
		}
		if err := r.Namespaces().Create(ctx, tenant.Namespace{Name: "default"}); !errors.Is(err, ports.ErrAlreadyExists) {
			t.Errorf("namespace create: %v, want ErrAlreadyExists", err)
		}
		got, err := r.Secrets().Get(ctx, "default", "k")
		if err == nil && (!got.Sensitive || got.Value != "v") {
			t.Errorf("read back %+v", got)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Log lines are stored even when they carry bytes PostgreSQL rejects in TEXT,
// and a line sent twice is stored once.
func TestLogsAcceptAnyBytesAndDeduplicate(t *testing.T) {
	_, s := open(t)
	ctx := t.Context()
	e := ports.LogEntry{Namespace: "default", RunID: "r1", WorkID: "w1", Attempt: 1, Seq: 1, Time: time.Now(),
		Level: "info", Source: "worker", Stream: "stdout", Message: "bin\x00ary \xff out"}
	if err := s.Tx(ctx, func(r ports.Repos) error {
		n, err := r.Logs().Append(ctx, e, e)
		if err == nil && n != 1 {
			t.Errorf("appended %d lines, want 1", n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Read(ctx, func(r ports.Repos) error {
		got, err := r.Logs().List(ctx, "r1", 0, 10)
		if err == nil && (len(got) != 1 || got[0].Message != "binary � out") {
			t.Errorf("logs: %+v", got)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Transactions run one at a time, as they do on SQLite: concurrent
// read-modify-write cycles never lose an update.
func TestTransactionsAreSerialised(t *testing.T) {
	_, s := open(t)
	ctx := context.Background()
	r0 := &run.Run{ID: "r", Namespace: "default", Workflow: "W", Version: "v", Inputs: []byte(`{}`), Phase: run.Phase("Running"), CreatedAt: time.Now()}
	if err := s.Tx(ctx, func(r ports.Repos) error { return r.Runs().Create(ctx, r0) }); err != nil {
		t.Fatal(err)
	}
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Tx(ctx, func(r ports.Repos) error {
				x, err := r.Runs().GetByID(ctx, "r")
				if err != nil {
					return err
				}
				x.HistoryLength++
				return r.Runs().Update(ctx, x) // fails with ErrConflict on a lost update
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Read(ctx, func(r ports.Repos) error {
		x, err := r.Runs().GetByID(ctx, "r")
		if err == nil && x.HistoryLength != n {
			t.Errorf("history_length = %d, want %d", x.HistoryLength, n)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
