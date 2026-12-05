// Package pgtest runs tests against PostgreSQL when FLYKE_TEST_POSTGRES_URL
// names a database, e.g.
//
//	FLYKE_TEST_POSTGRES_URL=postgres://flyke:flyke@localhost:5432/flyke?sslmode=disable go test ./...
//
// Each test gets an empty schema of its own, dropped when the test ends.
package pgtest

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// Env names the variable holding the test database URL.
const Env = "FLYKE_TEST_POSTGRES_URL"

// URL returns a database URL for a fresh schema, or "" when Env is unset
// (the test then uses SQLite).
func URL(t testing.TB) string {
	t.Helper()
	base := os.Getenv(Env)
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s: %v", Env, err)
	}
	db, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "flyke_test_" + hex.EncodeToString(b)
	if _, err := db.Exec(`CREATE SCHEMA ` + schema); err != nil {
		db.Close()
		t.Fatalf("create test schema: %v", err)
	}
	// Registered before the test's own cleanups, so it runs after them
	// (once the server using the schema has shut down).
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		db.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// Require is URL for tests that only make sense on PostgreSQL: it skips the
// test when Env is unset.
func Require(t testing.TB) string {
	t.Helper()
	if os.Getenv(Env) == "" {
		t.Skipf("set %s to run PostgreSQL tests", Env)
	}
	return URL(t)
}
