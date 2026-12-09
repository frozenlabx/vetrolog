package localstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"vetrolog/internal/db/types"
)

const legacyImportedKey = "legacy_connections_json_imported_at"

// LegacySource is the old JSON connection store (db.Store).
type LegacySource interface {
	LoadAll() ([]types.ConnectionConfig, error)
}

// ImportLegacy copies connections from the old ~/.vetrolog/connections.json
// store into the local database, once. The JSON file is left untouched, so an
// older VetroLog version still finds its connections. If the old file cannot
// be read, nothing is imported or recorded and the next start tries again.
// It returns how many connections were imported.
func (r *ConnectionRepo) ImportLegacy(src LegacySource) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, done, err := r.db.GetKV(ctx, legacyImportedKey); err != nil || done {
		return 0, err
	}

	list, err := src.LoadAll()
	if err != nil {
		return 0, fmt.Errorf("reading the old connections file: %w", err)
	}

	tx, err := r.db.sql.BeginTx(ctx, nil) // immediate: one process imports
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var done int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM kv WHERE key = ?", legacyImportedKey).Scan(&done); err != nil {
		return 0, err
	}
	if done > 0 {
		return 0, nil // another process imported meanwhile
	}

	now := time.Now().UnixMilli()
	imported := 0
	for _, cfg := range list {
		if cfg.ID == "" {
			continue
		}
		plain, secrets := splitSecrets(cfg)
		sealed, err := r.seal(cfg.ID, secrets)
		if err != nil {
			return 0, fmt.Errorf("could not encrypt the secrets of %q: %w", cfg.Name, err)
		}
		created, updated := plain.CreatedAt, plain.UpdatedAt
		if created == 0 {
			created = now
		}
		if updated == 0 {
			updated = created
		}
		plain.ID = ""
		configJSON, err := json.Marshal(plain)
		if err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO connections (id, config, secrets, created_at, updated_at, deleted_at, sync_dirty)
			VALUES (?, ?, ?, ?, ?, NULL, 1) ON CONFLICT(id) DO NOTHING`,
			cfg.ID, string(configJSON), sealed, created, updated)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			imported++
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO kv(key, value) VALUES(?, ?)",
		legacyImportedKey, strconv.FormatInt(now, 10)); err != nil {
		return 0, err
	}
	return imported, tx.Commit()
}
