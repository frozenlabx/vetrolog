package core

import (
	"os"
	"path/filepath"
	"testing"

	"vetrolog/internal/db"
	"vetrolog/internal/db/types"
)

func TestNewBuildsOneSetOfServices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_TELEMETRY", "0")
	s := New("desktop", 8787)
	if s.Conns == nil || s.Auth == nil || s.Telemetry == nil {
		t.Fatalf("missing service: %+v", s)
	}
	if s.Conns.Store() == nil {
		t.Fatal("connection manager has no store")
	}
}

func TestHashSubjectID(t *testing.T) {
	if HashSubjectID("") != "" {
		t.Fatal("empty id should stay empty")
	}
	// sha256("abc")
	if got := HashSubjectID("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("HashSubjectID = %s", got)
	}
}

func seedLegacy(t *testing.T, home string, names ...string) {
	t.Helper()
	s, err := db.NewStoreWithPath(filepath.Join(home, ".vetrolog", "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if _, err := s.Save(&types.ConnectionConfig{Name: n, Engine: types.EnginePostgres, Host: "h", Password: "pw-" + n}); err != nil {
			t.Fatal(err)
		}
	}
}

// First start after updating: saved connections move into the local
// database, keep their passwords, and appear exactly once.
func TestNewMovesSavedConnectionsIntoLocalDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VETROLOG_TELEMETRY", "0")
	seedLegacy(t, home, "prod", "staging")

	for start := 0; start < 2; start++ {
		s := New("desktop", 8787)
		if s.Local == nil {
			t.Fatal("local database not opened")
		}
		all, err := s.Conns.Store().LoadAll()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 2 || all[0].Name != "prod" || all[0].Password != "pw-prod" || all[1].Password != "pw-staging" {
			t.Fatalf("start %d: %+v", start, all)
		}
		s.Local.Close()
	}
	if _, err := os.Stat(filepath.Join(home, ".vetrolog", "vetrolog.db")); err != nil {
		t.Fatal(err)
	}
}

// If the local database cannot be used, connections keep working from the
// old file instead of disappearing.
func TestNewFallsBackToJSONWhenDatabaseUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("VETROLOG_TELEMETRY", "0")
	seedLegacy(t, home, "prod")
	// Something that is not a database where the database should be.
	if err := os.MkdirAll(filepath.Join(home, ".vetrolog", "vetrolog.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := New("desktop", 8787)
	if s.Local != nil {
		t.Fatal("expected the local database to be unavailable")
	}
	all, err := s.Conns.Store().LoadAll()
	if err != nil || len(all) != 1 || all[0].Password != "pw-prod" {
		t.Fatalf("fallback: %+v, %v", all, err)
	}
	if _, err := s.Conns.Store().Save(&types.ConnectionConfig{Name: "new", Engine: types.EnginePostgres}); err != nil {
		t.Fatalf("saving in fallback mode: %v", err)
	}
}
