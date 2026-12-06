// Package postgres opens the PostgreSQL store, for production installs. The
// repositories themselves are in package sqlstore, shared with SQLite.
package postgres

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver (pure Go)

	"github.com/flyke-org/flyke/flyke/internal/adapter/store/sqlstore"
)

//go:embed schema.sql
var schema string

// lockKey identifies Flyke's advisory lock ("flyke" in ASCII). Every write
// transaction and every migration holds it until it commits.
const lockKey int64 = 0x666c796b65

// Dialect is PostgreSQL's. The application expects its transactions to run
// one after another, as they do on SQLite's single connection: each one
// starts by taking Flyke's advisory lock, released when it commits or rolls
// back. Reads outside a transaction (Store.Read) do not take it.
var Dialect = &sqlstore.Dialect{
	Name:               "postgres",
	DollarPlaceholders: true,
	WaitOrder:          "seq",
	BeginTx: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, lockKey)
		return err
	},
}

// IsURL reports whether a database URL names PostgreSQL
// (postgres:// or postgresql://).
func IsURL(url string) bool {
	return strings.HasPrefix(url, "postgres://") || strings.HasPrefix(url, "postgresql://")
}

// Open connects to a database and creates or upgrades Flyke's tables in it.
// dsn is a URL such as postgres://user:pass@host:5432/flyke?sslmode=require
// or a libpq keyword string; the libpq PG* environment variables fill in
// what it leaves out.
func Open(dsn string) (*sqlstore.Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	db.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return sqlstore.New(db, Dialect), nil
}

// migrate applies the schema in one transaction, under the advisory lock, so
// control planes starting together do not race on it.
func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := Dialect.BeginTx(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO namespaces (name, shared_workers, created_at)
		VALUES ('default', 1, $1) ON CONFLICT DO NOTHING`, time.Now().UTC().UnixNano()); err != nil {
		return fmt.Errorf("seed namespaces: %w", err)
	}
	return tx.Commit()
}
