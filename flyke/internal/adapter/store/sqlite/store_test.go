package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/flyke-org/flyke/flyke/internal/app/ports"
)

// A database created before the retry columns existed is upgraded in place.
func TestOpenAddsColumnsToExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile("testdata/schema_v0.sql") // the schema of the first release
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(old)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO runs (id, namespace, workflow, version, inputs, labels, phase, created_at)
		VALUES ('old-run', 'default', 'W', 'v', '{}', '{}', 'Succeeded', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range addedColumns {
		var n int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.column).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s.%s missing (%v)", c.table, c.column, err)
		}
	}
	if err := s.Read(t.Context(), func(r ports.Repos) error {
		got, err := r.Runs().GetByID(t.Context(), "old-run")
		if err == nil && got.Retry != nil {
			t.Errorf("existing run has a retry plan after migration: %+v", got.Retry)
		}
		return err
	}); err != nil {
		t.Fatalf("existing run unreadable after migration: %v", err)
	}
	// Opening again is a no-op.
	s.Close()
	if s2, err := Open(path); err != nil {
		t.Fatal(err)
	} else {
		s2.Close()
	}
}
