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
	"strconv"
	"strings"
	"time"

	"vetrolog/internal/db/types"
)

// Kinds of local records that sync.
const (
	KindConnection = "connection"
	KindSavedQuery = "saved_query"
	KindPref       = "pref"
	KindWorkspace  = "workspace"
)

// SyncedPrefs are the preferences that sync across devices. Open tabs are
// per device, and AI settings hold API keys: neither syncs.
var SyncedPrefs = []string{PrefAppearance}

// SyncRecord is one local record as the sync engine sees it: its full
// content (with secrets, for connections) as JSON.
type SyncRecord struct {
	Kind      string
	ID        string // connection id, saved query id or preference key
	UpdatedAt int64  // unix ms; changes on every write
	Deleted   bool
	Dirty     bool            // changed here since it was last synced
	Data      json.RawMessage // nil when deleted
}

// ErrNotSyncable means a record can't be synced (e.g. its secrets can't be
// decrypted on this device, or it is a local file connection).
var ErrNotSyncable = errors.New("not syncable")

// nextStamp is a write time after prev, so a compare-and-set on updated_at
// always sees a change.
func nextStamp(prev int64) int64 {
	now := time.Now().UnixMilli()
	if now <= prev {
		return prev + 1
	}
	return now
}

// ---- connections ----------------------------------------------------------

// Syncable reports whether a connection syncs: SQLite connections point at a
// file on this computer, so they stay local.
func Syncable(cfg *types.ConnectionConfig) bool { return cfg.Engine != types.EngineSQLite }

func (r *ConnectionRepo) syncRecord(id, configJSON string, blob []byte, updated int64, deleted *int64, dirty int) (SyncRecord, error) {
	rec := SyncRecord{Kind: KindConnection, ID: id, UpdatedAt: updated, Deleted: deleted != nil, Dirty: dirty == 1}
	if rec.Deleted {
		return rec, nil
	}
	var cfg types.ConnectionConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return rec, ErrNotSyncable
	}
	cfg.ID = id
	if !Syncable(&cfg) {
		return rec, ErrNotSyncable
	}
	s, err := r.open(id, blob)
	if err != nil {
		return rec, ErrNotSyncable // never sync a connection whose secrets are unreadable
	}
	joinSecrets(&cfg, s)
	cfg.UpdatedAt = updated
	data, err := json.Marshal(cfg)
	rec.Data = data
	return rec, err
}

// SyncRecords returns the connections (all, or only those changed since
// they were last synced), including deletions. Unsyncable ones are skipped.
func (r *ConnectionRepo) SyncRecords(dirtyOnly bool) ([]SyncRecord, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	q := "SELECT id, config, secrets, updated_at, deleted_at, sync_dirty FROM connections"
	if dirtyOnly {
		q += " WHERE sync_dirty = 1"
	}
	rows, err := r.db.sql.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncRecord
	for rows.Next() {
		var id, configJSON string
		var blob []byte
		var updated int64
		var deleted *int64
		var dirty int
		if err := rows.Scan(&id, &configJSON, &blob, &updated, &deleted, &dirty); err != nil {
			return nil, err
		}
		rec, err := r.syncRecord(id, configJSON, blob, updated, deleted, dirty)
		if errors.Is(err, ErrNotSyncable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SyncGet returns one connection as a sync record, or nil if there is no
// row (or it can't sync).
func (r *ConnectionRepo) SyncGet(id string) (*SyncRecord, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	var configJSON string
	var blob []byte
	var updated int64
	var deleted *int64
	var dirty int
	err := r.db.sql.QueryRowContext(ctx, "SELECT config, secrets, updated_at, deleted_at, sync_dirty FROM connections WHERE id = ?", id).
		Scan(&configJSON, &blob, &updated, &deleted, &dirty)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec, err := r.syncRecord(id, configJSON, blob, updated, deleted, dirty)
	if errors.Is(err, ErrNotSyncable) {
		return nil, nil
	}
	return &rec, err
}

// currentStamp reads a row's updated_at (0 if there is no row).
func currentStamp(ctx context.Context, tx *sql.Tx, table, idCol, id string) (int64, error) {
	var updated int64
	err := tx.QueryRowContext(ctx, "SELECT updated_at FROM "+table+" WHERE "+idCol+" = ?", id).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return updated, err
}

// SyncApply writes rec (from another device, or merged) if the row still
// has updated_at == expect (0: no row), so a local edit made meanwhile is
// never overwritten. dirty marks it as still to be uploaded. It returns
// whether it wrote, and the row's new updated_at.
func (r *ConnectionRepo) SyncApply(rec SyncRecord, expect int64, dirty bool) (bool, int64, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	cur, err := currentStamp(ctx, tx, "connections", "id", rec.ID)
	if err != nil || cur != expect {
		return false, cur, err
	}
	stamp := nextStamp(cur)
	if rec.Deleted {
		if cur == 0 {
			return true, 0, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE connections SET secrets = NULL, deleted_at = ?, updated_at = ?, sync_dirty = ? WHERE id = ?`,
			stamp, stamp, boolInt(dirty), rec.ID); err != nil {
			return false, 0, err
		}
		return true, stamp, tx.Commit()
	}
	var cfg types.ConnectionConfig
	if err := json.Unmarshal(rec.Data, &cfg); err != nil {
		return false, 0, fmt.Errorf("connection from sync is damaged: %w", err)
	}
	plain, secrets := splitSecrets(cfg)
	sealed, err := r.seal(rec.ID, secrets)
	if err != nil {
		return false, 0, err
	}
	created := plain.CreatedAt
	if created == 0 {
		created = stamp
	}
	plain.ID, plain.UpdatedAt = "", 0
	configJSON, err := json.Marshal(plain)
	if err != nil {
		return false, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO connections (id, config, secrets, created_at, updated_at, deleted_at, sync_dirty)
		VALUES (?, ?, ?, ?, ?, NULL, ?)
		ON CONFLICT(id) DO UPDATE SET config = excluded.config, secrets = excluded.secrets,
			updated_at = excluded.updated_at, deleted_at = NULL, sync_dirty = excluded.sync_dirty`,
		rec.ID, string(configJSON), sealed, created, stamp, boolInt(dirty)); err != nil {
		return false, 0, err
	}
	return true, stamp, tx.Commit()
}

// SyncMarkClean records that the version written at updatedAt is uploaded
// (a newer local edit keeps its dirty flag).
func (r *ConnectionRepo) SyncMarkClean(id string, updatedAt int64) error {
	return markClean(r.db, "connections", "id", id, updatedAt)
}

func markClean(d *DB, table, idCol, id string, updatedAt int64) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	_, err := d.sql.ExecContext(ctx, "UPDATE "+table+" SET sync_dirty = 0 WHERE "+idCol+" = ? AND updated_at = ?", id, updatedAt)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- saved queries ----------------------------------------------------------

func savedQueryRecord(q SavedQuery, deleted, dirty bool) (SyncRecord, error) {
	rec := SyncRecord{Kind: KindSavedQuery, ID: q.ID, UpdatedAt: q.UpdatedAt, Deleted: deleted, Dirty: dirty}
	if deleted {
		return rec, nil
	}
	data, err := json.Marshal(q)
	rec.Data = data
	return rec, err
}

const savedQueryColumns = "id, name, folder, description, query, created_at, updated_at, deleted_at, sync_dirty"

func scanSavedQuery(sc interface{ Scan(...any) error }) (SavedQuery, bool, bool, error) {
	var q SavedQuery
	var deleted *int64
	var dirty int
	err := sc.Scan(&q.ID, &q.Name, &q.Folder, &q.Description, &q.Query, &q.CreatedAt, &q.UpdatedAt, &deleted, &dirty)
	return q, deleted != nil, dirty == 1, err
}

// SyncRecords returns the saved queries (all, or only unsynced changes).
func (r *SavedQueryRepo) SyncRecords(dirtyOnly bool) ([]SyncRecord, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	q := "SELECT " + savedQueryColumns + " FROM saved_queries"
	if dirtyOnly {
		q += " WHERE sync_dirty = 1"
	}
	rows, err := r.db.sql.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncRecord
	for rows.Next() {
		sq, deleted, dirty, err := scanSavedQuery(rows)
		if err != nil {
			return nil, err
		}
		rec, err := savedQueryRecord(sq, deleted, dirty)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SyncGet returns one saved query as a sync record, or nil.
func (r *SavedQueryRepo) SyncGet(id string) (*SyncRecord, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	sq, deleted, dirty, err := scanSavedQuery(r.db.sql.QueryRowContext(ctx, "SELECT "+savedQueryColumns+" FROM saved_queries WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec, err := savedQueryRecord(sq, deleted, dirty)
	return &rec, err
}

// SyncApply is ConnectionRepo.SyncApply for saved queries.
func (r *SavedQueryRepo) SyncApply(rec SyncRecord, expect int64, dirty bool) (bool, int64, error) {
	var q SavedQuery
	if !rec.Deleted {
		if err := json.Unmarshal(rec.Data, &q); err != nil {
			return false, 0, fmt.Errorf("saved query from sync is damaged: %w", err)
		}
		if err := cleanSavedQuery(&q); err != nil {
			return false, 0, err
		}
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	cur, err := currentStamp(ctx, tx, "saved_queries", "id", rec.ID)
	if err != nil || cur != expect {
		return false, cur, err
	}
	stamp := nextStamp(cur)
	if rec.Deleted {
		if cur == 0 {
			return true, 0, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE saved_queries SET query = '', description = '', deleted_at = ?, updated_at = ?, sync_dirty = ? WHERE id = ?`,
			stamp, stamp, boolInt(dirty), rec.ID); err != nil {
			return false, 0, err
		}
		return true, stamp, tx.Commit()
	}
	if q.CreatedAt == 0 {
		q.CreatedAt = stamp
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO saved_queries (id, name, folder, description, query, created_at, updated_at, deleted_at, sync_dirty)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?)
		ON CONFLICT(id) DO UPDATE SET name = excluded.name, folder = excluded.folder, description = excluded.description,
			query = excluded.query, updated_at = excluded.updated_at, deleted_at = NULL, sync_dirty = excluded.sync_dirty`,
		rec.ID, q.Name, q.Folder, q.Description, q.Query, q.CreatedAt, stamp, boolInt(dirty)); err != nil {
		return false, 0, err
	}
	return true, stamp, tx.Commit()
}

// SyncMarkClean records that the version written at updatedAt is uploaded.
func (r *SavedQueryRepo) SyncMarkClean(id string, updatedAt int64) error {
	return markClean(r.db, "saved_queries", "id", id, updatedAt)
}

// ---- preferences --------------------------------------------------------------

func syncedPref(key string) bool {
	for _, k := range SyncedPrefs {
		if k == key {
			return true
		}
	}
	return false
}

func (r *PrefsRepo) prefRecord(key string, blob []byte, updated int64) (SyncRecord, error) {
	rec := SyncRecord{Kind: KindPref, ID: key, UpdatedAt: updated}
	n := r.aead.NonceSize()
	if len(blob) < n {
		return rec, ErrNotSyncable
	}
	plain, err := r.aead.Open(nil, blob[:n], blob[n:], prefAAD(key))
	if err != nil {
		return rec, ErrNotSyncable
	}
	rec.Data = plain
	return rec, nil
}

// SyncRecords returns the synced preferences (all, or unsynced changes).
func (r *PrefsRepo) SyncRecords(dirtyOnly bool) ([]SyncRecord, error) {
	var out []SyncRecord
	for _, key := range SyncedPrefs {
		rec, dirty, err := r.syncGet(key)
		if err != nil {
			return nil, err
		}
		if rec != nil && (dirty || !dirtyOnly) {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (r *PrefsRepo) syncGet(key string) (*SyncRecord, bool, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	var blob []byte
	var updated int64
	var dirty int
	err := r.db.sql.QueryRowContext(ctx, "SELECT value, updated_at, sync_dirty FROM prefs WHERE key = ?", key).Scan(&blob, &updated, &dirty)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	rec, err := r.prefRecord(key, blob, updated)
	if errors.Is(err, ErrNotSyncable) {
		return nil, false, nil
	}
	rec.Dirty = dirty == 1
	return &rec, rec.Dirty, err
}

// SyncGet returns a synced preference as a sync record, or nil.
func (r *PrefsRepo) SyncGet(key string) (*SyncRecord, error) {
	if !syncedPref(key) {
		return nil, nil
	}
	rec, _, err := r.syncGet(key)
	return rec, err
}

// SyncApply is ConnectionRepo.SyncApply for preferences (which are never
// deleted).
func (r *PrefsRepo) SyncApply(rec SyncRecord, expect int64, dirty bool) (bool, int64, error) {
	if !syncedPref(rec.ID) {
		return false, 0, fmt.Errorf("%w: %q", ErrUnknownPref, rec.ID)
	}
	if rec.Deleted {
		return true, expect, nil
	}
	if !json.Valid(rec.Data) || len(rec.Data) > MaxPrefSize {
		return false, 0, InvalidPrefError(rec.ID + " from sync is not valid")
	}
	nonce := make([]byte, r.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return false, 0, err
	}
	blob := r.aead.Seal(nonce, nonce, rec.Data, prefAAD(rec.ID))
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	cur, err := currentStamp(ctx, tx, "prefs", "key", rec.ID)
	if err != nil || cur != expect {
		return false, cur, err
	}
	stamp := nextStamp(cur)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO prefs(key, value, updated_at, sync_dirty) VALUES(?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, sync_dirty = excluded.sync_dirty`,
		rec.ID, blob, stamp, boolInt(dirty)); err != nil {
		return false, 0, err
	}
	return true, stamp, tx.Commit()
}

// SyncMarkClean records that the version written at updatedAt is uploaded.
func (r *PrefsRepo) SyncMarkClean(key string, updatedAt int64) error {
	return markClean(r.db, "prefs", "key", key, updatedAt)
}

// ---- sync state -----------------------------------------------------------------

// SyncItem links a local record to its server item.
type SyncItem struct {
	ItemID  string
	VaultID string
	Kind    string
	LocalID string
	Rev     int64
	HLC     string          // JSON of the last synced version's clock
	Base    json.RawMessage // last synced content (merge base); may be nil
}

// SyncState stores SyncItems, with bases encrypted under the local data key
// (they hold connection secrets).
type SyncState struct {
	db   *DB
	aead cipher.AEAD
}

// NewSyncState uses key (32 bytes) to encrypt merge bases.
func NewSyncState(d *DB, key []byte) (*SyncState, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &SyncState{db: d, aead: aead}, nil
}

func baseAAD(itemID string) []byte { return []byte("vetrolog.local.syncbase.v1|" + itemID) }

func (s *SyncState) scan(sc interface{ Scan(...any) error }) (*SyncItem, error) {
	var it SyncItem
	var blob []byte
	if err := sc.Scan(&it.ItemID, &it.VaultID, &it.Kind, &it.LocalID, &it.Rev, &it.HLC, &blob); err != nil {
		return nil, err
	}
	if n := s.aead.NonceSize(); len(blob) > n {
		if plain, err := s.aead.Open(nil, blob[:n], blob[n:], baseAAD(it.ItemID)); err == nil {
			it.Base = plain
		}
	}
	return &it, nil
}

const syncItemColumns = "item_id, vault_id, kind, local_id, rev, hlc, base"

func (s *SyncState) one(where string, args ...any) (*SyncItem, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	it, err := s.scan(s.db.sql.QueryRowContext(ctx, "SELECT "+syncItemColumns+" FROM sync_items WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// Item returns the sync state of a server item, or nil.
func (s *SyncState) Item(itemID string) (*SyncItem, error) { return s.one("item_id = ?", itemID) }

// ByLocal returns the sync state of a local record, or nil.
func (s *SyncState) ByLocal(vaultID, kind, localID string) (*SyncItem, error) {
	return s.one("vault_id = ? AND kind = ? AND local_id = ?", vaultID, kind, localID)
}

// List returns every synced item of a vault.
func (s *SyncState) List(vaultID string) ([]SyncItem, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	rows, err := s.db.sql.QueryContext(ctx, "SELECT "+syncItemColumns+" FROM sync_items WHERE vault_id = ?", vaultID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncItem
	for rows.Next() {
		it, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// Put stores it (replacing the state of the same item).
func (s *SyncState) Put(it SyncItem) error {
	var blob []byte
	if it.Base != nil {
		nonce := make([]byte, s.aead.NonceSize())
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			return err
		}
		blob = s.aead.Seal(nonce, nonce, it.Base, baseAAD(it.ItemID))
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	_, err := s.db.sql.ExecContext(ctx, `INSERT INTO sync_items(item_id, vault_id, kind, local_id, rev, hlc, base) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_id) DO UPDATE SET vault_id = excluded.vault_id, kind = excluded.kind, local_id = excluded.local_id,
			rev = excluded.rev, hlc = excluded.hlc, base = excluded.base`,
		it.ItemID, it.VaultID, it.Kind, it.LocalID, it.Rev, it.HLC, blob)
	return err
}

// Delete forgets an item.
func (s *SyncState) Delete(itemID string) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	_, err := s.db.sql.ExecContext(ctx, "DELETE FROM sync_items WHERE item_id = ?", itemID)
	return err
}

func seqKey(vaultID string) string { return "sync.seq." + vaultID }

// Seq is the last change number pulled from a vault (0: none yet).
func (s *SyncState) Seq(vaultID string) (int64, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	v, ok, err := s.db.GetKV(ctx, seqKey(vaultID))
	if err != nil || !ok {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// SetSeq records the last change number pulled from a vault.
func (s *SyncState) SetSeq(vaultID string, seq int64) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	return s.db.SetKV(ctx, seqKey(vaultID), strconv.FormatInt(seq, 10))
}

// Reset forgets all sync state (signed out, or another account). Local
// records are kept and marked to upload again.
func (s *SyncState) Reset() error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := s.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM sync_items",
		"DELETE FROM remote_workspaces",
		"DELETE FROM kv WHERE key LIKE 'sync.seq.%'",
		"UPDATE connections SET sync_dirty = 1",
		"UPDATE saved_queries SET sync_dirty = 1",
		"UPDATE prefs SET sync_dirty = 1",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- leader lease -------------------------------------------------------------

// AcquireLease takes (or renews) a named lease for owner for ttl, if no
// other owner holds an unexpired one. VetroLog processes on one computer use
// it so only one of them syncs at a time.
func (d *DB) AcquireLease(name, owner string, ttl time.Duration) (bool, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	key := "lease." + name
	now := time.Now().UnixMilli()
	var v string
	err = tx.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = ?", key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil {
		holder, expiry, _ := strings.Cut(v, "|")
		exp, _ := strconv.ParseInt(expiry, 10, 64)
		if holder != owner && exp > now {
			return false, nil
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, owner+"|"+strconv.FormatInt(now+ttl.Milliseconds(), 10)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ReleaseLease gives up a lease held by owner.
func (d *DB) ReleaseLease(name, owner string) error {
	ctx, cancel := ctxTimeout()
	defer cancel()
	_, err := d.sql.ExecContext(ctx, "DELETE FROM kv WHERE key = ? AND value LIKE ?", "lease."+name, owner+"|%")
	return err
}
