package server_test

import (
	"testing"

	"github.com/flyke-org/flyke/flyke/internal/adapter/store/postgres/pgtest"
)

// dbURL is the database of a test server: SQLite unless
// FLYKE_TEST_POSTGRES_URL is set, then a fresh PostgreSQL schema.
func dbURL(t *testing.T) string { return pgtest.URL(t) }
