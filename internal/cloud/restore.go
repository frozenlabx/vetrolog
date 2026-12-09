package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/api"
	"vetrolog/internal/localstore"
)

// ErrSyncOff means this device doesn't sync (yet): signed out, waiting for
// approval or for the recovery key to be confirmed.
var ErrSyncOff = errors.New("cloud sync isn't on for this device")

// ErrChangedMeanwhile means a record changed while it was being restored.
var ErrChangedMeanwhile = errors.New("it changed while restoring; try again")

// HistoryEntry is one saved version of a synced record, newest first.
type HistoryEntry struct {
	Rev     int64     `json:"rev"`
	At      time.Time `json:"at"`
	Device  string    `json:"device,omitempty"` // name of the device that saved it
	Deleted bool      `json:"deleted"`
	// Data is the record as saved (nil for deletions and unreadable versions).
	Data json.RawMessage `json:"data,omitempty"`
	// Unreadable: this version can't be decrypted on this device.
	Unreadable bool `json:"unreadable,omitempty"`
}

// Conflict is a conflict copy: two devices changed the same saved query's
// SQL, and the version from this device was kept as a copy.
type Conflict struct {
	Kind       string    `json:"kind"`
	ID         string    `json:"id"`         // the copy
	OriginalID string    `json:"originalId"` // the record both devices edited
	Name       string    `json:"name"`
	At         time.Time `json:"at"`
}

// DeviceWorkspace is another device's open tabs.
type DeviceWorkspace struct {
	DeviceID   string                    `json:"deviceId"`
	DeviceName string                    `json:"deviceName"`
	Platform   string                    `json:"platform"`
	Surface    string                    `json:"surface"`
	Tabs       []localstore.WorkspaceTab `json:"tabs"`
	Active     int                       `json:"active"`
	Omitted    int                       `json:"omitted,omitempty"`
	SavedAt    int64                     `json:"savedAt"`
}

// restorable kinds have history and can be restored.
func restorable(kind string) bool {
	return kind == localstore.KindConnection || kind == localstore.KindSavedQuery || kind == localstore.KindPref
}

// syncEngine returns an engine for reading the vault. Caller holds s.op.
func (s *Service) syncEngine(ctx context.Context) (*engine, error) {
	if !s.Available() {
		return nil, ErrNotConfigured
	}
	s.mu.Lock()
	opts := s.sync
	s.mu.Unlock()
	if opts == nil {
		return nil, ErrSyncOff
	}
	vault, err := s.syncVault(ctx)
	if errors.Is(err, errNotReady) || errors.Is(err, ErrNotSignedIn) {
		return nil, ErrSyncOff
	}
	if err != nil {
		return nil, err
	}
	return &engine{s: s, opts: opts, vault: vault}, nil
}

func (s *Service) deviceNames() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := map[string]string{}
	if s.keys != nil {
		for _, d := range s.keys.Devices {
			names[d.ID] = d.Name
		}
	}
	return names
}

// History returns the saved versions of a synced record (connection, saved
// query or synced preference), newest first.
func (s *Service) History(ctx context.Context, kind, localID string) ([]HistoryEntry, error) {
	if !restorable(kind) {
		return nil, errors.New("no history is kept for this")
	}
	s.op.Lock()
	defer s.op.Unlock()
	e, err := s.syncEngine(ctx)
	if err != nil {
		return nil, err
	}
	return e.history(ctx, kind, localID)
}

func (e *engine) history(ctx context.Context, kind, localID string) ([]HistoryEntry, error) {
	itemID := itemIDFor(kind, localID)
	var versions []protocol.ItemVersion
	err := e.s.call(ctx, func(access string) (err error) {
		versions, err = e.s.api.Versions(ctx, access, e.vault.ID, itemID)
		return err
	})
	if api.IsStatus(err, http.StatusNotFound) {
		return []HistoryEntry{}, nil // never synced
	}
	if err != nil {
		return nil, err
	}
	names := e.s.deviceNames()
	out := make([]HistoryEntry, 0, len(versions))
	for _, v := range versions {
		h := HistoryEntry{Rev: v.Rev, At: v.CreatedAt, Deleted: v.Deleted, Device: names[v.UpdatedBy]}
		if !v.Deleted {
			p, err := e.open(protocol.Item{ID: itemID, Type: kindTypes[kind], Rev: v.Rev, KeyVersion: v.KeyVersion, Ciphertext: v.Ciphertext})
			if err != nil || p.Kind != kind || p.LocalID != localID {
				h.Unreadable = true
			} else {
				h.Data = p.Data
			}
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rev > out[j].Rev })
	return out, nil
}

// RestoreVersion makes an earlier version of a record the current one (on
// every device, as a new version: history is kept). Paths that only make
// sense on this device (key files, SQLite files) stay as they are here.
func (s *Service) RestoreVersion(ctx context.Context, kind, localID string, rev int64) error {
	if !restorable(kind) {
		return errors.New("this can't be restored")
	}
	s.op.Lock()
	defer s.op.Unlock()
	e, err := s.syncEngine(ctx)
	if err != nil {
		return err
	}
	entries, err := e.history(ctx, kind, localID)
	if err != nil {
		return err
	}
	for _, h := range entries {
		if h.Rev != rev {
			continue
		}
		if h.Data == nil {
			return errors.New("that version can't be restored")
		}
		if _, err := e.restoreRecord(kind, localID, h.Data); err != nil {
			return err
		}
		s.Nudge()
		return nil
	}
	return errors.New("that version no longer exists")
}

// RestoreSnapshot brings back everything as it was at a moment: records
// changed or deleted since are restored; records created since are kept.
// It returns how many records were restored.
func (s *Service) RestoreSnapshot(ctx context.Context, at time.Time) (int, error) {
	if at.After(s.now()) {
		return 0, errors.New("pick a moment in the past")
	}
	s.op.Lock()
	defer s.op.Unlock()
	e, err := s.syncEngine(ctx)
	if err != nil {
		return 0, err
	}
	var snap *protocol.Snapshot
	if err := s.call(ctx, func(access string) (err error) {
		snap, err = s.api.Snapshot(ctx, access, e.vault.ID, at)
		return err
	}); err != nil {
		return 0, err
	}
	restored := 0
	for _, it := range snap.Items {
		p, err := e.open(it)
		if err != nil || !restorable(p.Kind) || e.opts.Sources[p.Kind] == nil {
			continue
		}
		ok, err := e.restoreRecord(p.Kind, p.LocalID, p.Data)
		if err != nil {
			return restored, err
		}
		if ok {
			restored++
		}
	}
	if restored > 0 {
		s.Nudge()
	}
	return restored, nil
}

// restoreRecord writes data as the current version of a record, as a local
// edit that then syncs. It reports false when nothing had to change.
func (e *engine) restoreRecord(kind, localID string, data json.RawMessage) (bool, error) {
	src := e.opts.Sources[kind]
	if src == nil {
		return false, ErrSyncOff
	}
	cur, err := src.SyncGet(localID)
	if err != nil {
		return false, err
	}
	var expect int64
	if cur != nil {
		expect = cur.UpdatedAt
		if !cur.Deleted {
			if sameContent(cur.Data, data) {
				return false, nil
			}
			if data, err = withDeviceLocal(kind, cur.Data, data); err != nil {
				return false, err
			}
		}
	}
	ok, _, err := src.SyncApply(localstore.SyncRecord{Kind: kind, ID: localID, Data: data}, expect, true)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrChangedMeanwhile
	}
	return true, nil
}

// Workspaces returns the open tabs of the user's other devices that still
// belong to the account, most recent first.
func (s *Service) Workspaces() ([]DeviceWorkspace, error) {
	s.mu.Lock()
	opts := s.sync
	s.mu.Unlock()
	if opts == nil {
		return []DeviceWorkspace{}, nil
	}
	src, ok := opts.Sources[localstore.KindWorkspace].(interface {
		Remote() ([]localstore.RemoteWorkspace, error)
	})
	if !ok {
		return []DeviceWorkspace{}, nil
	}
	list, err := src.Remote()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	devices := map[string]protocol.DevicePublic{}
	self := ""
	if sess := s.loadSessionLocked(); sess != nil {
		self = sess.Device.ID
	}
	if s.keys != nil {
		for _, d := range s.keys.Devices {
			if d.Status == protocol.DeviceActive && d.ID != self {
				devices[d.ID] = d
			}
		}
	}
	s.mu.Unlock()
	out := []DeviceWorkspace{}
	for _, w := range list {
		d, ok := devices[w.DeviceID]
		if !ok || len(w.Tabs) == 0 {
			continue
		}
		out = append(out, DeviceWorkspace{
			DeviceID: w.DeviceID, DeviceName: d.Name, Platform: d.Platform,
			Surface: w.Surface, Tabs: w.Tabs, Active: w.Active, Omitted: w.Omitted, SavedAt: w.SavedAt,
		})
	}
	return out, nil
}

// DeviceID returns this device's cloud id ("" when signed out).
func (s *Service) DeviceID() string {
	if !s.Available() {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.loadSessionLocked(); sess != nil {
		return sess.Device.ID
	}
	return ""
}

// ---- conflicts ------------------------------------------------------------------

func readConflicts(ctx context.Context, kv KV) []Conflict {
	var list []Conflict
	if v, ok, err := kv.GetKV(ctx, kvConflicts); err == nil && ok {
		_ = json.Unmarshal([]byte(v), &list)
	}
	return list
}

func writeConflicts(ctx context.Context, kv KV, list []Conflict) error {
	if len(list) > 100 {
		list = list[len(list)-100:]
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return kv.SetKV(ctx, kvConflicts, string(b))
}

func addConflict(ctx context.Context, kv KV, c Conflict) error {
	return writeConflicts(ctx, kv, append(readConflicts(ctx, kv), c))
}

// Conflicts returns the conflict copies still to review (ones the user has
// deleted or renamed drop off).
func (s *Service) Conflicts(ctx context.Context) ([]Conflict, error) {
	s.mu.Lock()
	opts := s.sync
	s.mu.Unlock()
	if opts == nil {
		return []Conflict{}, nil
	}
	return s.conflicts(ctx, opts)
}

func (s *Service) conflicts(ctx context.Context, opts *SyncOptions) ([]Conflict, error) {
	all := readConflicts(ctx, opts.DB)
	out := []Conflict{}
	for _, c := range all {
		src := opts.Sources[c.Kind]
		if src == nil {
			continue
		}
		rec, err := src.SyncGet(c.ID)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.Deleted {
			continue
		}
		out = append(out, c)
	}
	if len(out) != len(all) {
		if err := writeConflicts(ctx, opts.DB, out); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.syncStatus.Conflicts = len(out)
	s.mu.Unlock()
	return out, nil
}

// DismissConflict removes a conflict copy from the list (keeping the copy).
func (s *Service) DismissConflict(ctx context.Context, id string) error {
	s.mu.Lock()
	opts := s.sync
	s.mu.Unlock()
	if opts == nil {
		return nil
	}
	list := readConflicts(ctx, opts.DB)
	out := list[:0]
	for _, c := range list {
		if c.ID != id {
			out = append(out, c)
		}
	}
	if err := writeConflicts(ctx, opts.DB, out); err != nil {
		return err
	}
	_, err := s.conflicts(ctx, opts)
	return err
}
