package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"vetrolog/internal/db/types"
)

// newTestEngine creates a SQLite file with a 3-row "users" table and connects an Engine to it.
func newTestEngine(t *testing.T) (*Engine, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sim.sqlite")

	setup, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO users (name) VALUES ('a'), ('b'), ('c')",
	} {
		if _, err := setup.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = setup.Close()

	e := NewEngine()
	if err := e.Connect(context.Background(), types.ConnectionConfig{FilePath: path}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })

	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = check.Close() })
	return e, check
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func userCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSimulateNeverPersists(t *testing.T) {
	ctx := context.Background()
	e, check := newTestEngine(t)

	cases := []struct {
		sql         string
		wantSuccess bool
	}{
		{"DELETE FROM users", true},
		{"UPDATE users SET name = 'z'", true},
		{"DROP TABLE users", true},
		{"CREATE TABLE extra (id INTEGER)", true},
		{"SELECT * FROM users", true},
		{"WITH x AS (SELECT 1) SELECT * FROM x", true},
		// Refused: could escape the rollback.
		{"DELETE FROM users; COMMIT", false},
		{"SELECT 1; DROP TABLE users", false},
		{"PRAGMA user_version = 7", false},
		{"VACUUM", false},
	}

	for _, c := range cases {
		res, err := e.SimulateQuery(ctx, c.sql)
		if err != nil {
			t.Fatalf("SimulateQuery(%q) error: %v", c.sql, err)
		}
		if res.Success != c.wantSuccess {
			t.Errorf("SimulateQuery(%q).Success = %v (err %q), want %v", c.sql, res.Success, res.Error, c.wantSuccess)
		}
		if !c.wantSuccess && !strings.Contains(res.Error, "Nothing was executed") {
			t.Errorf("SimulateQuery(%q) refusal message = %q", c.sql, res.Error)
		}

		// Whatever the outcome, the database must be unchanged.
		if !tableExists(t, check, "users") {
			t.Fatalf("after simulating %q: users table is gone", c.sql)
		}
		if tableExists(t, check, "extra") {
			t.Fatalf("after simulating %q: extra table was created", c.sql)
		}
		if n := userCount(t, check); n != 3 {
			t.Fatalf("after simulating %q: users has %d rows, want 3", c.sql, n)
		}
	}

	var version int
	if err := check.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 0 {
		t.Fatalf("user_version = %d, want 0", version)
	}
}

func TestSimulateReportsAffectedRows(t *testing.T) {
	e, _ := newTestEngine(t)
	res, err := e.SimulateQuery(context.Background(), "-- tidy up\nDELETE FROM users WHERE id > 1;")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.AffectedRows != 2 || !res.IsMutation {
		t.Fatalf("got %+v, want success with 2 affected rows", res)
	}
	if len(res.PreviewRows) != 2 {
		t.Fatalf("PreviewRows = %d, want 2", len(res.PreviewRows))
	}
}

func TestExplainRefusesUnsafeInput(t *testing.T) {
	e, check := newTestEngine(t)
	ctx := context.Background()

	for _, q := range []string{"SELECT 1; DROP TABLE users", "DROP TABLE users"} {
		res, err := e.ExplainQuery(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if res.Success {
			t.Errorf("ExplainQuery(%q) succeeded, want refusal", q)
		}
	}
	if !tableExists(t, check, "users") {
		t.Fatal("users table is gone after explain")
	}

	res, err := e.ExplainQuery(ctx, "SELECT * FROM users WHERE id = 1")
	if err != nil || !res.Success {
		t.Fatalf("ExplainQuery(select) = %+v, %v; want success", res, err)
	}
}

func TestExecuteWithCTEReturnsRows(t *testing.T) {
	e, _ := newTestEngine(t)
	res, err := e.ExecuteQuery(context.Background(), "WITH x AS (SELECT name FROM users) SELECT * FROM x", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 3 {
		t.Fatalf("WITH query returned %d rows, want 3 (%+v)", len(res.Rows), res)
	}
}
