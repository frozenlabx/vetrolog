package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"vetrolog/cloud/migrations"
)

// adminURL is a Postgres superuser URL (CI: a postgres service container).
// Tests that need a database are skipped without it.
func adminURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("VETROLOG_TEST_DATABASE_URL")
	if u == "" {
		t.Skip("VETROLOG_TEST_DATABASE_URL not set")
	}
	return u
}

func withUser(t *testing.T, base, user, db string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, "test-password")
	u.Path = "/" + db
	return u.String()
}

func exec(t *testing.T, ctx context.Context, dsn string, sqls ...string) {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	for _, s := range sqls {
		if _, err := c.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// neonLikeDatabase recreates Neon's setup: a database owned by a role that
// can create roles but is not a superuser, set up with deploy/neon-roles.sql.
func neonLikeDatabase(t *testing.T) (migratorURL, appURL string) {
	t.Helper()
	ctx := context.Background()
	admin := adminURL(t)
	db := fmt.Sprintf("vl_test_%d", time.Now().UnixNano())
	cleanup := func() {
		c, err := pgx.Connect(ctx, admin)
		if err != nil {
			return
		}
		defer c.Close(ctx)
		_, _ = c.Exec(ctx, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
		for _, r := range []string{"vetrolog_app", "vetrolog_migrator", "vl_test_owner"} {
			_, _ = c.Exec(ctx, "DROP ROLE IF EXISTS "+r)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	exec(t, ctx, admin,
		"CREATE ROLE vl_test_owner LOGIN CREATEROLE CREATEDB PASSWORD 'test-password'",
		"CREATE DATABASE "+db+" OWNER vl_test_owner",
	)
	script, err := os.ReadFile("../../deploy/neon-roles.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := strings.ReplaceAll(string(script), "neondb", db)
	sql = strings.ReplaceAll(sql, "REPLACE_WITH_A_LONG_RANDOM_PASSWORD", "test-password")
	sql = strings.ReplaceAll(sql, "REPLACE_WITH_ANOTHER_LONG_RANDOM_PASSWORD", "test-password")
	exec(t, ctx, withUser(t, admin, "vl_test_owner", db), sql)
	return withUser(t, admin, "vetrolog_migrator", db), withUser(t, admin, "vetrolog_app", db)
}

func TestMigrationsApplyOnceAndAppRoleIsLeastPrivilege(t *testing.T) {
	migratorURL, appURL := neonLikeDatabase(t)
	ctx := context.Background()
	ms, err := LoadMigrations(migrations.FS)
	if err != nil || len(ms) == 0 {
		t.Fatalf("migrations: %v (%d)", err, len(ms))
	}
	n, err := Migrate(ctx, migratorURL, ms)
	if err != nil || n != len(ms) {
		t.Fatalf("first migrate = %d, %v", n, err)
	}
	if n, err := Migrate(ctx, migratorURL, ms); err != nil || n != 0 {
		t.Fatalf("second migrate = %d, %v; want 0", n, err)
	}

	// The API's role, through the pool it uses in production.
	pool, err := Open(ctx, appURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	allowed := []string{
		"INSERT INTO app.users(id, google_sub, email) VALUES ('0190a0a0-0000-7000-8000-000000000001', 'sub-1', 'a@example.com')",
		"UPDATE app.users SET name = 'A' WHERE google_sub = 'sub-1'",
		"SELECT count(*) FROM app.users",
		"INSERT INTO app.audit_events(action, prev_hash, hash) VALUES ('test', '\\x00', '\\x01')",
		"SELECT count(*) FROM app.recovery_challenges", // tables from later migrations too
	}
	for _, s := range allowed {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Errorf("app role should be able to: %s: %v", s, err)
		}
	}
	denied := []string{
		"CREATE TABLE app.evil(id int)",
		"DROP TABLE app.users",
		"ALTER TABLE app.users ADD COLUMN x int",
		"UPDATE app.audit_events SET action = 'tampered'",
		"DELETE FROM app.audit_events",
		"TRUNCATE app.audit_events",
		"DELETE FROM public.schema_migrations",
	}
	for _, s := range denied {
		if _, err := pool.Exec(ctx, s); err == nil {
			t.Errorf("app role must not be able to: %s", s)
		}
	}
}

func TestLoadMigrationsRejectsBadNames(t *testing.T) {
	ms, err := LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range ms {
		if m.Version != i+1 {
			t.Fatalf("migration %s: numbers must be 1, 2, 3… without gaps", m.Name)
		}
	}
}
