// Package localstore is VetroLog's local database: ~/.vetrolog/vetrolog.db.
//
// It is SQLite in WAL mode, so the desktop app and the VS Code daemon can
// read and write it at the same time. Every write transaction takes the write
// lock up front (BEGIN IMMEDIATE), so concurrent writers wait instead of
// failing. Rows are never hard-deleted while sync may still need them:
// deletes leave a tombstone.
package localstore

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// DB is an open local database.
type DB struct {
	sql  *sql.DB
	path string

	hookMu  sync.Mutex
	onWrite func()
}

// SetOnWrite sets a function called after every local change the user
// makes (not after changes written by sync), e.g. to schedule a sync.
func (d *DB) SetOnWrite(fn func()) {
	d.hookMu.Lock()
	defer d.hookMu.Unlock()
	d.onWrite = fn
}

func (d *DB) wrote() {
	d.hookMu.Lock()
	fn := d.onWrite
	d.hookMu.Unlock()
	if fn != nil {
		fn()
	}
}

// migrations[i] upgrades the schema from version i to i+1. Append only.
var migrations = []string{
	// v1: saved connections and a small key/value table.
	`CREATE TABLE connections (
		id         TEXT PRIMARY KEY,
		config     TEXT NOT NULL,           -- connection JSON without secrets
		secrets    BLOB,                    -- encrypted JSON of the secrets
		created_at INTEGER NOT NULL,        -- unix ms
		updated_at INTEGER NOT NULL,        -- unix ms
		deleted_at INTEGER,                 -- unix ms; tombstone kept for sync
		sync_dirty INTEGER NOT NULL DEFAULT 1
	);
	CREATE TABLE kv (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`,
	// v2: saved queries.
	`CREATE TABLE saved_queries (
		id          TEXT PRIMARY KEY,
		name        TEXT NOT NULL,
		folder      TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		query       TEXT NOT NULL,
		created_at  INTEGER NOT NULL,
		updated_at  INTEGER NOT NULL,
		deleted_at  INTEGER,
		sync_dirty  INTEGER NOT NULL DEFAULT 1
	);
	CREATE INDEX saved_queries_by_folder ON saved_queries(deleted_at, folder, name);`,
	// v3: preferences (open tabs per app, AI and appearance settings).
	`CREATE TABLE prefs (
		key        TEXT PRIMARY KEY,
		value      BLOB NOT NULL,           -- encrypted JSON
		updated_at INTEGER NOT NULL,        -- unix ms
		sync_dirty INTEGER NOT NULL DEFAULT 1
	);`,
	// v4: cloud sync state: which server item each local record is, the
	// revision and clock last synced, and the last synced copy (encrypted;
	// the base of three-way merges).
	`CREATE TABLE sync_items (
		item_id  TEXT PRIMARY KEY,
		vault_id TEXT NOT NULL,
		kind     TEXT NOT NULL,
		local_id TEXT NOT NULL,
		rev      INTEGER NOT NULL,
		hlc      TEXT NOT NULL,
		base     BLOB
	);
	CREATE UNIQUE INDEX sync_items_by_local ON sync_items(vault_id, kind, local_id);`,
	// v5: the open tabs of the user's other devices ("continue from
	// another device"); data is encrypted under the local data key.
	`CREATE TABLE remote_workspaces (
		id         TEXT PRIMARY KEY,
		data       BLOB NOT NULL,
		updated_at INTEGER NOT NULL
	);`,
}

// Open opens (creating if needed) the database at path and brings its schema
// up to date.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Set("_txlock", "immediate")
	sqlDB, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	d := &DB{sql: sqlDB, path: path}
	if err := d.migrate(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("local database %s: %w", path, err)
	}
	// The database holds encrypted secrets and private metadata.
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(p); err == nil {
			_ = os.Chmod(p, 0o600)
		}
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.sql.Close() }

// Path is the database file.
func (d *DB) Path() string { return d.path }

func (d *DB) migrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tx, err := d.sql.BeginTx(ctx, nil) // immediate: one process migrates at a time
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("created by a newer VetroLog (schema %d, this version knows %d); please update VetroLog", version, len(migrations))
	}
	for v := version; v < len(migrations); v++ {
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	if version != len(migrations) {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetKV returns the value stored under key, and whether it exists.
func (d *DB) GetKV(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := d.sql.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = ?", key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetKV stores value under key.
func (d *DB) SetKV(ctx context.Context, key, value string) error {
	_, err := d.sql.ExecContext(ctx,
		"INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}
