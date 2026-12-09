package localstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func newPrefs(t *testing.T) (*PrefsRepo, *DB) {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "vetrolog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	r, err := NewPrefsRepo(d, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func TestPrefsRoundTripAndOverwrite(t *testing.T) {
	r, _ := newPrefs(t)
	if v, err := r.Get(PrefSettingsAI); err != nil || v != nil {
		t.Fatalf("empty Get = %s, %v; want nil, nil", v, err)
	}
	if err := r.Set(PrefSettingsAI, json.RawMessage(`{"provider":"openai","openaiApiKey":"sk-secret"}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.Set(PrefSettingsAI, json.RawMessage(`{"provider":"gemini"}`)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Get(PrefSettingsAI)
	if err != nil || string(v) != `{"provider":"gemini"}` {
		t.Fatalf("Get = %s, %v", v, err)
	}
}

func TestPrefsEncryptedAtRest(t *testing.T) {
	r, d := newPrefs(t)
	if err := r.Set(PrefSettingsAI, json.RawMessage(`{"openaiApiKey":"sk-very-secret"}`)); err != nil {
		t.Fatal(err)
	}
	var blob []byte
	if err := d.sql.QueryRow("SELECT value FROM prefs WHERE key = ?", PrefSettingsAI).Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("sk-very-secret")) {
		t.Fatal("API key stored in plaintext")
	}
	// A value moved to another key must not decrypt (bound to its key).
	if _, err := d.sql.Exec("INSERT INTO prefs(key, value, updated_at) VALUES(?, ?, 0)", PrefAppearance, blob); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(PrefAppearance); err == nil {
		t.Fatal("value copied to another key decrypted")
	}
	// Another key cannot read it either.
	other, err := NewPrefsRepo(d, bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Get(PrefSettingsAI); err == nil {
		t.Fatal("decrypted with the wrong key")
	}
}

func TestPrefsRejectsUnknownKeysAndBadValues(t *testing.T) {
	r, _ := newPrefs(t)
	if err := r.Set("anything", json.RawMessage(`{}`)); !errors.Is(err, ErrUnknownPref) {
		t.Fatalf("unknown key: %v", err)
	}
	if _, err := r.Get("anything"); !errors.Is(err, ErrUnknownPref) {
		t.Fatalf("unknown key Get: %v", err)
	}
	var invalid InvalidPrefError
	if err := r.Set(PrefAppearance, json.RawMessage(`{not json`)); !errors.As(err, &invalid) {
		t.Fatalf("bad JSON: %v", err)
	}
	big := json.RawMessage(`"` + strings.Repeat("x", MaxPrefSize) + `"`)
	if err := r.Set(PrefWorkspaceWeb, big); !errors.As(err, &invalid) {
		t.Fatalf("too large: %v", err)
	}
}
