// Package sqlstore implements ports.Store on database/sql. The repositories
// are written once, in SQL that SQLite and PostgreSQL both accept; a Dialect
// covers the few places where the two differ. The sqlite and postgres
// packages open a database, create its schema and hand it to New.
package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flyke-org/flyke/flyke/internal/app/ports"
)

// Dialect describes how one database engine differs from the SQL the
// repositories are written in. Queries use "?" placeholders, or "?N" for a
// numbered one reused within a query.
type Dialect struct {
	Name string
	// DollarPlaceholders rewrites "?" and "?N" to "$N" (PostgreSQL).
	DollarPlaceholders bool
	// BeginTx runs first in every transaction Tx opens. The application
	// expects its transactions to run one at a time, which SQLite does by
	// itself (one connection); PostgreSQL takes a lock here.
	BeginTx func(ctx context.Context, tx *sql.Tx) error
	// WaitOrder is the expression that orders waits by creation.
	WaitOrder string

	cache sync.Map // query -> rewritten query
}

func (d *Dialect) rebind(q string) string {
	if !d.DollarPlaceholders {
		return q
	}
	if v, ok := d.cache.Load(q); ok {
		return v.(string)
	}
	out := Rebind(q)
	d.cache.Store(q, out)
	return out
}

// Rebind rewrites "?" placeholders to "$1", "$2"… in order and "?N" to "$N",
// leaving quoted strings alone.
func Rebind(q string) string {
	var b strings.Builder
	b.Grow(len(q) + 8)
	n, quoted := 0, false
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch {
		case c == '\'':
			quoted = !quoted
		case c == '?' && !quoted:
			j := i + 1
			for j < len(q) && q[j] >= '0' && q[j] <= '9' {
				j++
			}
			b.WriteByte('$')
			if j > i+1 {
				b.WriteString(q[i+1 : j])
				i = j - 1
			} else {
				n++
				b.WriteString(strconv.Itoa(n))
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Store implements ports.Store.
type Store struct {
	db *sql.DB
	d  *Dialect
}

// New wraps a database whose schema is already in place.
func New(db *sql.DB, d *Dialect) *Store { return &Store{db: db, d: d} }

// DB is the underlying database, for migrations and tests.
func (s *Store) DB() *sql.DB { return s.db }

// Dialect names the database engine ("sqlite", "postgres").
func (s *Store) Dialect() string { return s.d.Name }

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Tx(ctx context.Context, fn func(ports.Repos) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if s.d.BeginTx != nil {
		if err := s.d.BeginTx(ctx, tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := fn(&repos{q: querier{tx, s.d}}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) Read(ctx context.Context, fn func(ports.Repos) error) error {
	return fn(&repos{q: querier{s.db, s.d}})
}

type rawQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// querier runs the repositories' queries in the store's dialect.
type querier struct {
	raw rawQuerier
	d   *Dialect
}

func (q querier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return q.raw.ExecContext(ctx, q.d.rebind(query), args...)
}

func (q querier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.raw.QueryContext(ctx, q.d.rebind(query), args...)
}

func (q querier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return q.raw.QueryRowContext(ctx, q.d.rebind(query), args...)
}

type repos struct{ q querier }

func (r *repos) Workflows() ports.WorkflowRepo   { return workflowRepo{r.q} }
func (r *repos) Runs() ports.RunRepo             { return runRepo{r.q} }
func (r *repos) History() ports.HistoryRepo      { return historyRepo{r.q} }
func (r *repos) Tasks() ports.TaskRepo           { return taskRepo{r.q} }
func (r *repos) Waits() ports.WaitRepo           { return waitRepo{r.q} }
func (r *repos) Events() ports.EventRepo         { return eventRepo{r.q} }
func (r *repos) Workers() ports.WorkerRepo       { return workerRepo{r.q} }
func (r *repos) Pools() ports.PoolRepo           { return poolRepo{r.q} }
func (r *repos) JoinTokens() ports.JoinTokenRepo { return tokenRepo{r.q} }
func (r *repos) Logs() ports.LogRepo             { return logRepo{r.q} }
func (r *repos) Schedules() ports.ScheduleRepo   { return scheduleRepo{r.q} }
func (r *repos) Secrets() ports.SecretRepo       { return secretRepo{r.q} }
func (r *repos) Namespaces() ports.NamespaceRepo { return namespaceRepo{r.q} }
func (r *repos) AccessTokens() ports.AccessTokenRepo {
	return accessTokenRepo{r.q}
}
func (r *repos) Bundles() ports.BundleRepo { return bundleRepo{r.q} }

// ------------------------------------------------------------- helpers ----

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ports.ErrNotFound
	}
	return err
}

// insertOnce runs an INSERT … ON CONFLICT DO NOTHING and reports
// ErrAlreadyExists when it inserted nothing. A failed statement would abort a
// PostgreSQL transaction, so a taken key must not be reported as an error.
func insertOnce(ctx context.Context, q querier, query string, args ...any) error {
	res, err := q.ExecContext(ctx, query+` ON CONFLICT DO NOTHING`, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ports.ErrAlreadyExists
	}
	return nil
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

// rawOrNull stores raw JSON, keeping SQL NULL for empty values.
func rawOrNull(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func fromRaw(ns sql.NullString) json.RawMessage {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	return json.RawMessage(ns.String)
}

func fromJSON[T any](s sql.NullString, out *T) {
	if s.Valid && s.String != "" && s.String != "null" {
		_ = json.Unmarshal([]byte(s.String), out)
	}
}

// text makes free-form text storable everywhere: PostgreSQL rejects NUL bytes
// and invalid UTF-8 in TEXT columns.
func text(s string) string {
	s = strings.ToValidUTF8(s, "�")
	return strings.ReplaceAll(s, "\x00", "")
}

func ns(t time.Time) int64 { return t.UTC().UnixNano() }

func nsPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().UnixNano()
}

func tFrom(n int64) time.Time { return time.Unix(0, n).UTC() }

func tPtr(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := tFrom(n.Int64)
	return &t
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
