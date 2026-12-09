package localstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
)

// Limits of a workspace as synced: it must fit one cloud item (64 KiB
// encrypted, padded). Tabs that don't fit are left out, never cut short.
const (
	maxWorkspaceBytes = 48 << 10
	maxWorkspaceTabs  = 30
	maxTabQueryBytes  = 16 << 10
)

// workspaceSurfaces maps a surface to the preference holding its tabs.
var workspaceSurfaces = map[string]string{
	"desktop": PrefWorkspaceDesktop,
	"web":     PrefWorkspaceWeb,
}

// WorkspaceTab is one open editor tab.
type WorkspaceTab struct {
	Title      string `json:"title"`
	Query      string `json:"query"`
	DatabaseID string `json:"databaseId,omitempty"`
}

// Workspace is the open tabs of one app (surface) on one device.
type Workspace struct {
	Surface string         `json:"surface"`
	Tabs    []WorkspaceTab `json:"tabs"`
	Active  int            `json:"active"`
	// Omitted counts tabs left out because they were too large to sync.
	Omitted int   `json:"omitted,omitempty"`
	SavedAt int64 `json:"savedAt"`
}

// RemoteWorkspace is another device's workspace, as last synced.
type RemoteWorkspace struct {
	DeviceID string `json:"deviceId"`
	Workspace
}

// WorkspaceRepo syncs open tabs: this device's tabs (from preferences) are
// uploaded; other devices' are kept to offer "continue from <device>", and
// never replace the tabs open here.
type WorkspaceRepo struct {
	db     *DB
	prefs  *PrefsRepo
	aead   cipher.AEAD
	device func() string // this device's cloud id ("" when signed out)
}

// NewWorkspaceRepo returns the workspace sync source. device returns the
// id records of this device are published under.
func NewWorkspaceRepo(d *DB, key []byte, prefs *PrefsRepo, device func() string) (*WorkspaceRepo, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &WorkspaceRepo{db: d, prefs: prefs, aead: aead, device: device}, nil
}

func workspaceAAD(id string) []byte { return []byte("vetrolog.local.workspace.v1|" + id) }

// own returns the surface of id if it is one of this device's workspaces.
func (r *WorkspaceRepo) own(id string) (string, bool) {
	dev := r.device()
	if dev == "" || !strings.HasPrefix(id, dev+"/") {
		return "", false
	}
	surface := strings.TrimPrefix(id, dev+"/")
	_, ok := workspaceSurfaces[surface]
	return surface, ok
}

// fromPref converts the stored tabs preference ({at, value: {tabs,
// activeTabId}}) into a Workspace that fits a cloud item.
func fromPref(surface string, raw []byte) (*Workspace, error) {
	var stored struct {
		At    int64 `json:"at"`
		Value struct {
			Tabs []struct {
				ID         string `json:"id"`
				Title      string `json:"title"`
				Query      string `json:"query"`
				DatabaseID string `json:"databaseId"`
			} `json:"tabs"`
			ActiveTabID string `json:"activeTabId"`
		} `json:"value"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, ErrNotSyncable
	}
	ws := &Workspace{Surface: surface, SavedAt: stored.At, Tabs: []WorkspaceTab{}}
	size := 256
	for _, t := range stored.Value.Tabs {
		n := len(t.Title) + len(t.Query) + len(t.DatabaseID) + 64
		if len(ws.Tabs) >= maxWorkspaceTabs || len(t.Query) > maxTabQueryBytes || size+n > maxWorkspaceBytes {
			ws.Omitted++
			continue
		}
		if t.ID == stored.Value.ActiveTabID {
			ws.Active = len(ws.Tabs)
		}
		ws.Tabs = append(ws.Tabs, WorkspaceTab{Title: t.Title, Query: t.Query, DatabaseID: t.DatabaseID})
		size += n
	}
	return ws, nil
}

func (r *WorkspaceRepo) ownRecord(surface string) (*SyncRecord, error) {
	rec, dirty, err := r.prefs.syncGet(workspaceSurfaces[surface])
	if err != nil || rec == nil {
		return nil, err
	}
	ws, err := fromPref(surface, rec.Data)
	if errors.Is(err, ErrNotSyncable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(ws)
	if err != nil {
		return nil, err
	}
	return &SyncRecord{Kind: KindWorkspace, ID: r.device() + "/" + surface, UpdatedAt: rec.UpdatedAt, Dirty: dirty, Data: data}, nil
}

// SyncRecords returns this device's workspaces (all, or unsynced changes).
func (r *WorkspaceRepo) SyncRecords(dirtyOnly bool) ([]SyncRecord, error) {
	if r.device() == "" {
		return nil, nil
	}
	var out []SyncRecord
	for _, surface := range []string{"desktop", "web"} {
		rec, err := r.ownRecord(surface)
		if err != nil {
			return nil, err
		}
		if rec != nil && (rec.Dirty || !dirtyOnly) {
			out = append(out, *rec)
		}
	}
	return out, nil
}

// SyncGet returns a workspace as a sync record, or nil.
func (r *WorkspaceRepo) SyncGet(id string) (*SyncRecord, error) {
	if surface, ok := r.own(id); ok {
		return r.ownRecord(surface)
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	var blob []byte
	var updated int64
	err := r.db.sql.QueryRowContext(ctx, "SELECT data, updated_at FROM remote_workspaces WHERE id = ?", id).Scan(&blob, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	plain, err := r.open(id, blob)
	if err != nil {
		return nil, nil // unreadable (e.g. new data key): treat as absent
	}
	return &SyncRecord{Kind: KindWorkspace, ID: id, UpdatedAt: updated, Data: plain}, nil
}

func (r *WorkspaceRepo) open(id string, blob []byte) ([]byte, error) {
	n := r.aead.NonceSize()
	if len(blob) < n {
		return nil, ErrNotSyncable
	}
	return r.aead.Open(nil, blob[:n], blob[n:], workspaceAAD(id))
}

// SyncApply stores another device's workspace. A copy of this device's own
// is ignored: the tabs open here are never replaced by sync.
func (r *WorkspaceRepo) SyncApply(rec SyncRecord, expect int64, dirty bool) (bool, int64, error) {
	if _, ok := r.own(rec.ID); ok {
		return true, expect, nil
	}
	ctx, cancel := ctxTimeout()
	defer cancel()
	tx, err := r.db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	cur, err := currentStamp(ctx, tx, "remote_workspaces", "id", rec.ID)
	if err != nil || cur != expect {
		return false, cur, err
	}
	if rec.Deleted {
		if _, err := tx.ExecContext(ctx, "DELETE FROM remote_workspaces WHERE id = ?", rec.ID); err != nil {
			return false, 0, err
		}
		return true, cur, tx.Commit()
	}
	var ws Workspace
	if len(rec.Data) > maxWorkspaceBytes*2 || json.Unmarshal(rec.Data, &ws) != nil {
		return false, 0, ErrNotSyncable
	}
	nonce := make([]byte, r.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return false, 0, err
	}
	blob := r.aead.Seal(nonce, nonce, rec.Data, workspaceAAD(rec.ID))
	stamp := nextStamp(cur)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO remote_workspaces(id, data, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
		rec.ID, blob, stamp); err != nil {
		return false, 0, err
	}
	return true, stamp, tx.Commit()
}

// SyncMarkClean records that this device's workspace is uploaded.
func (r *WorkspaceRepo) SyncMarkClean(id string, updatedAt int64) error {
	surface, ok := r.own(id)
	if !ok {
		return nil
	}
	return markClean(r.db, "prefs", "key", workspaceSurfaces[surface], updatedAt)
}

// Remote returns the other devices' workspaces, most recent first.
func (r *WorkspaceRepo) Remote() ([]RemoteWorkspace, error) {
	ctx, cancel := ctxTimeout()
	defer cancel()
	rows, err := r.db.sql.QueryContext(ctx, "SELECT id, data FROM remote_workspaces")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemoteWorkspace
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		if _, ok := r.own(id); ok {
			continue
		}
		plain, err := r.open(id, blob)
		if err != nil {
			continue
		}
		var w RemoteWorkspace
		if json.Unmarshal(plain, &w.Workspace) != nil {
			continue
		}
		w.DeviceID, _, _ = strings.Cut(id, "/")
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SavedAt > out[j].SavedAt })
	return out, rows.Err()
}
