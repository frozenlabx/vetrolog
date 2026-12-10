package localstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Preference keys. Only these can be stored: the table is not a general
// key/value store for the UI.
const (
	PrefWorkspaceDesktop = "workspace.desktop" // open editor tabs in the desktop app
	PrefWorkspaceWeb     = "workspace.web"     // open editor tabs in VS Code / browser
	PrefSettingsAI       = "settings.ai"       // AI provider, model and API keys
	PrefAppearance       = "settings.appearance"
)

var allowedPrefs = map[string]bool{
	PrefWorkspaceDesktop: true,
	PrefWorkspaceWeb:     true,
	PrefSettingsAI:       true,
	PrefAppearance:       true,
}

// MaxPrefSize bounds one preference value (open tabs hold whole queries).
const MaxPrefSize = 8 << 20

// ErrUnknownPref is returned for a key that is not a known preference.
var ErrUnknownPref = errors.New("unknown preference")

// InvalidPrefError explains why a value was refused.
type InvalidPrefError string

func (e InvalidPrefError) Error() string { return string(e) }

// PrefsRepo stores small JSON documents (preferences) in the local database,
// encrypted under the local data key: AI settings include API keys.
type PrefsRepo struct {
	db   *DB
	aead cipher.AEAD
}

// NewPrefsRepo uses key (32 bytes, AES-256-GCM) to encrypt values.
func NewPrefsRepo(d *DB, key []byte) (*PrefsRepo, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &PrefsRepo{db: d, aead: aead}, nil
}

func prefAAD(key string) []byte { return []byte("vetrolog.local.pref.v1|" + key) }

// Get returns the JSON stored under key, or nil if nothing is stored.
func (r *PrefsRepo) Get(key string) (json.RawMessage, error) {
	if !allowedPrefs[key] {
		return nil, fmt.Errorf("%w: %q", ErrUnknownPref, key)
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	var blob []byte
	err := r.db.sql.QueryRowContext(ctx, "SELECT value FROM prefs WHERE key = ?", key).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n := r.aead.NonceSize()
	if len(blob) < n {
		return nil, fmt.Errorf("preference %s is damaged", key)
	}
	plain, err := r.aead.Open(nil, blob[:n], blob[n:], prefAAD(key))
	if err != nil {
		return nil, fmt.Errorf("preference %s could not be decrypted: %w", key, err)
	}
	return plain, nil
}

// Set stores value (a JSON document) under key.
func (r *PrefsRepo) Set(key string, value json.RawMessage) error {
	if !allowedPrefs[key] {
		return fmt.Errorf("%w: %q", ErrUnknownPref, key)
	}
	if len(value) > MaxPrefSize {
		return InvalidPrefError(fmt.Sprintf("%s is too large (%d bytes, limit %d)", key, len(value), MaxPrefSize))
	}
	if !json.Valid(value) {
		return InvalidPrefError(key + " is not valid JSON")
	}
	nonce := make([]byte, r.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	blob := r.aead.Seal(nonce, nonce, value, prefAAD(key))
	ctx, cancel := ctxTimeout()
	defer cancel()
	_, err := r.db.sql.ExecContext(ctx, `
		INSERT INTO prefs(key, value, updated_at, sync_dirty) VALUES(?, ?, ?, 1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, sync_dirty = 1`,
		key, blob, time.Now().UnixMilli())
	// Only preferences that sync schedule a sync: open tabs change with every
	// keystroke and are uploaded on the regular schedule instead.
	if err == nil && syncedPref(key) {
		r.db.wrote()
	}
	return err
}
