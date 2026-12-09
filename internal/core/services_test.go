package core

import (
	"testing"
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
