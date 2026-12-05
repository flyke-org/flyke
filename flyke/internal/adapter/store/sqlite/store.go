// Package sqlite opens the SQLite store (pure Go driver, no cgo). It is the
// default store: local development and single-node installs. The repositories
// themselves are in package sqlstore, shared with PostgreSQL.
package sqlite

import (
	"database/sql"
	_ "embed"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"github.com/flyke-org/flyke/flyke/internal/adapter/store/sqlstore"
)

//go:embed schema.sql
var schema string

// Dialect is SQLite's: "?" placeholders, and one connection already runs
// transactions one at a time.
var Dialect = &sqlstore.Dialect{Name: "sqlite", WaitOrder: "rowid"}

// Open opens (and migrates) a database. path ":memory:" gives an ephemeral store.
func Open(path string) (*sqlstore.Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)&_pragma=synchronous(NORMAL)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serialises transactions: simple and correct for SQLite.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return sqlstore.New(db, Dialect), nil
}

// addedColumns are columns introduced after a table was first created.
// CREATE TABLE IF NOT EXISTS leaves existing tables alone, so they are added
// here; every entry must be nullable or have a default.
var addedColumns = []struct{ table, column, ddl string }{
	{"runs", "retry_of", "TEXT NOT NULL DEFAULT ''"},
	{"runs", "retry_plan", "TEXT"},
	{"tasks", "reused_from", "TEXT NOT NULL DEFAULT ''"},
	{"secrets", "sensitive", "INTEGER NOT NULL DEFAULT 0"},
	{"pools", "namespace", "TEXT NOT NULL DEFAULT ''"},
	{"workers", "namespace", "TEXT NOT NULL DEFAULT ''"},
	{"workflows", "activated_at", "INTEGER"},
}

func migrate(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	for _, c := range addedColumns {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.column, c.ddl)); err != nil {
				return fmt.Errorf("add %s.%s: %w", c.table, c.column, err)
			}
		}
	}
	for _, q := range []string{
		`CREATE INDEX IF NOT EXISTS runs_retry_of ON runs (retry_of)`,
		`CREATE INDEX IF NOT EXISTS runs_version ON runs (namespace, workflow, version)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return seedNamespaces(db)
}

// seedNamespaces makes namespaces first-class on databases created before
// multi-tenancy: "default" always exists, and every namespace already in use
// becomes a row. Those keep access to shared workers and to the bundles their
// workflows reference, so nothing that ran before stops running.
func seedNamespaces(db *sql.DB) error {
	now := time.Now().UTC().UnixNano()
	for _, q := range []string{
		`INSERT OR IGNORE INTO namespaces (name, shared_workers, created_at) VALUES ('default', 1, ?1)`,
		`INSERT OR IGNORE INTO namespaces (name, shared_workers, created_at)
			SELECT namespace, 1, ?1 FROM workflows WHERE namespace != ''
			UNION SELECT namespace, 1, ?1 FROM runs WHERE namespace != ''
			UNION SELECT namespace, 1, ?1 FROM secrets WHERE namespace != ''`,
		`INSERT OR IGNORE INTO bundle_owners (namespace, digest, created_at)
			SELECT DISTINCT namespace, json_extract(source, '$.bundle_digest'), ?1 FROM workflows
			WHERE COALESCE(json_extract(source, '$.bundle_digest'), '') != ''`,
	} {
		if _, err := db.Exec(q, now); err != nil {
			return fmt.Errorf("seed namespaces: %w", err)
		}
	}
	return nil
}
