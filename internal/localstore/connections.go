package localstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"vetrolog/internal/db/types"
)

// passwordMask is what the API shows instead of a stored secret
// (db.PasswordMask); saving it back means "keep the stored secret".
const passwordMask = "••••••••"

// ConnectionRepo stores saved connections in the local database. It is a
// drop-in replacement for the JSON-file db.Store (same methods and
// behaviour), with secrets encrypted per row under the local data key and
// deletes kept as tombstones for sync.
type ConnectionRepo struct {
	db   *DB
	aead cipher.AEAD
}

// connSecrets are the fields of a connection that are encrypted at rest.
type connSecrets struct {
	Password      string `json:"password,omitempty"`
	SSHPassword   string `json:"sshPassword,omitempty"`
	SSHPassphrase string `json:"sshPassphrase,omitempty"`
	SSHPrivateKey string `json:"sshPrivateKey,omitempty"` // only a pasted key, never a path
}

// NewConnectionRepo uses key (32 bytes, AES-256-GCM) to encrypt secrets.
func NewConnectionRepo(d *DB, key []byte) (*ConnectionRepo, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &ConnectionRepo{db: d, aead: aead}, nil
}

func ctxTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
}

// splitSecrets moves the secret fields out of cfg (a copy) into s.
func splitSecrets(cfg types.ConnectionConfig) (types.ConnectionConfig, connSecrets) {
	var s connSecrets
	s.Password, cfg.Password = cfg.Password, ""
	if cfg.SSH != nil {
		ssh := *cfg.SSH
		s.SSHPassword, ssh.Password = ssh.Password, ""
		s.SSHPassphrase, ssh.Passphrase = ssh.Passphrase, ""
		if isInlinePrivateKey(ssh.PrivateKey) || ssh.PrivateKey == passwordMask {
			s.SSHPrivateKey, ssh.PrivateKey = ssh.PrivateKey, ""
		}
		cfg.SSH = &ssh
	}
	return cfg, s
}

func joinSecrets(cfg *types.ConnectionConfig, s connSecrets) {
	cfg.Password = s.Password
	if cfg.SSH != nil {
		cfg.SSH.Password = s.SSHPassword
		cfg.SSH.Passphrase = s.SSHPassphrase
		if s.SSHPrivateKey != "" {
			cfg.SSH.PrivateKey = s.SSHPrivateKey
		}
	}
}

func isInlinePrivateKey(v string) bool { return strings.Contains(v, "-----BEGIN") }

// The row id is bound into the ciphertext, so secrets copied onto another
// row cannot be decrypted there.
func aad(id string) []byte { return []byte("vetrolog.local.connection.v1|" + id) }

func (r *ConnectionRepo) seal(id string, s connSecrets) ([]byte, error) {
	if s == (connSecrets{}) {
		return nil, nil
	}
	plain, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, r.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return r.aead.Seal(nonce, nonce, plain, aad(id)), nil
}

func (r *ConnectionRepo) open(id string, blob []byte) (connSecrets, error) {
	var s connSecrets
	if len(blob) == 0 {
		return s, nil
	}
	n := r.aead.NonceSize()
	if len(blob) < n {
		return s, errors.New("secrets too short")
	}
	plain, err := r.aead.Open(nil, blob[:n], blob[n:], aad(id))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(plain, &s)
}

// load returns the live (not deleted) connections, decrypted, in the order
// they were first saved.
func (r *ConnectionRepo) load(ctx context.Context, q queryer, where string, args ...any) ([]types.ConnectionConfig, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT id, config, secrets FROM connections WHERE deleted_at IS NULL"+where+" ORDER BY rowid", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []types.ConnectionConfig{}
	for rows.Next() {
		var id, configJSON string
		var blob []byte
		if err := rows.Scan(&id, &configJSON, &blob); err != nil {
			return nil, err
		}
		var cfg types.ConnectionConfig
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return nil, fmt.Errorf("saved connection %s is damaged: %w", id, err)
		}
		cfg.ID = id
		if s, err := r.open(id, blob); err != nil {
			// Never hand ciphertext on as a password; the stored value is kept
			// until the user enters the secret again.
			log.Printf("[LocalStore] cannot decrypt the secrets of connection %q; they must be entered again", cfg.Name)
		} else {
			joinSecrets(&cfg, s)
		}
		list = append(list, cfg)
	}
	return list, rows.Err()
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// LoadAll returns every saved connection with its secrets decrypted.
func (r *ConnectionRepo) LoadAll() ([]types.ConnectionConfig, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	return r.load(ctx, r.db.sql, "")
}

// ListSummaries returns the connections without secrets, for lists.
func (r *ConnectionRepo) ListSummaries() ([]types.ConnectionSummary, error) {
	all, err := r.LoadAll()
	if err != nil {
		return nil, err
	}
	out := make([]types.ConnectionSummary, len(all))
	for i := range all {
		out[i] = summaryOf(&all[i])
	}
	return out, nil
}

// Get returns one connection with its secrets decrypted.
func (r *ConnectionRepo) Get(id string) (*types.ConnectionConfig, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	list, err := r.load(ctx, r.db.sql, " AND id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("connection not found with id: %s", id)
	}
	return &list[0], nil
}

// Save inserts or updates cfg. An empty or masked secret keeps the stored one.
// Saving the id of a deleted connection brings it back.
func (r *ConnectionRepo) Save(cfg *types.ConnectionConfig) (*types.ConnectionSummary, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	if cfg.ID == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return nil, err
		}
		cfg.ID = id.String()
		cfg.CreatedAt = now
	}
	cfg.UpdatedAt = now

	plain, incoming := splitSecrets(*cfg)

	// Merge with what is stored: keep secrets the caller did not send.
	var stored connSecrets
	var storedCreated int64
	var blob []byte
	err = tx.QueryRowContext(ctx, "SELECT secrets, created_at FROM connections WHERE id = ?", cfg.ID).Scan(&blob, &storedCreated)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return nil, err
	default:
		if stored, err = r.open(cfg.ID, blob); err != nil {
			stored = connSecrets{} // unreadable: only what the caller sends now
		}
		if plain.CreatedAt == 0 {
			plain.CreatedAt = storedCreated
		}
	}
	keep := func(in, old string) string {
		if in == "" || in == passwordMask {
			return old
		}
		return in
	}
	merged := connSecrets{
		Password:      keep(incoming.Password, stored.Password),
		SSHPassword:   keep(incoming.SSHPassword, stored.SSHPassword),
		SSHPassphrase: keep(incoming.SSHPassphrase, stored.SSHPassphrase),
		SSHPrivateKey: keep(incoming.SSHPrivateKey, stored.SSHPrivateKey),
	}
	if plain.SSH == nil {
		merged.SSHPassword, merged.SSHPassphrase, merged.SSHPrivateKey = "", "", ""
	} else if plain.SSH.PrivateKey != "" {
		merged.SSHPrivateKey = "" // switched to a key file path
	}
	if plain.CreatedAt == 0 {
		plain.CreatedAt = now
	}

	sealed, err := r.seal(cfg.ID, merged)
	if err != nil {
		// Refuse to save rather than store a secret in plain text.
		return nil, fmt.Errorf("could not encrypt the connection's secrets: %w", err)
	}
	plain.ID = ""
	configJSON, err := json.Marshal(plain)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO connections (id, config, secrets, created_at, updated_at, deleted_at, sync_dirty)
		VALUES (?, ?, ?, ?, ?, NULL, 1)
		ON CONFLICT(id) DO UPDATE SET
			config = excluded.config, secrets = excluded.secrets,
			updated_at = excluded.updated_at, deleted_at = NULL, sync_dirty = 1`,
		cfg.ID, string(configJSON), sealed, plain.CreatedAt, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.db.wrote()
	cfg.CreatedAt = plain.CreatedAt
	sum := summaryOf(cfg)
	return &sum, nil
}

// Delete removes a connection. Its row stays as a tombstone (without secrets)
// so other devices can learn about the delete. Deleting an unknown id is not
// an error.
func (r *ConnectionRepo) Delete(id string) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	now := time.Now().UnixMilli()
	res, err := r.db.sql.ExecContext(ctx, `
		UPDATE connections SET secrets = NULL, deleted_at = ?, updated_at = ?, sync_dirty = 1
		WHERE id = ? AND deleted_at IS NULL`, now, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.db.wrote()
	}
	return nil
}

func summaryOf(c *types.ConnectionConfig) types.ConnectionSummary {
	return types.ConnectionSummary{
		ID:          c.ID,
		Name:        c.Name,
		Engine:      c.Engine,
		Host:        c.Host,
		Port:        c.Port,
		Database:    c.Database,
		ColorTag:    c.ColorTag,
		Environment: c.Environment,
		SafeMode:    c.SafeMode,
		FilePath:    c.FilePath,
		HasSSH:      c.SSH != nil && c.SSH.Enabled,
		UpdatedAt:   c.UpdatedAt,
	}
}
