package cloud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/api"
	"vetrolog/internal/cloud/crypto"
	"vetrolog/internal/localstore"
)

// Source is one kind of local record that syncs (localstore repos).
type Source interface {
	SyncRecords(dirtyOnly bool) ([]localstore.SyncRecord, error)
	SyncGet(id string) (*localstore.SyncRecord, error)
	SyncApply(rec localstore.SyncRecord, expect int64, dirty bool) (bool, int64, error)
	SyncMarkClean(id string, updatedAt int64) error
}

// SyncOptions connect the sync engine to the local database.
type SyncOptions struct {
	DB      *localstore.DB
	State   *localstore.SyncState
	Sources map[string]Source // by localstore.Kind*
}

// SyncStatus is shown in the UI.
type SyncStatus struct {
	// Ready: this device syncs (signed in, approved, keys confirmed).
	Ready      bool       `json:"ready"`
	Syncing    bool       `json:"syncing"`
	LastSyncAt *time.Time `json:"lastSyncAt,omitempty"`
	LastError  string     `json:"lastError,omitempty"`
	// Changes counts changes received from other devices; the UI reloads
	// its lists when it moves.
	Changes int64 `json:"changes"`
	// Conflicts counts conflict copies to review (see Conflicts).
	Conflicts int `json:"conflicts"`
}

// Sync timing.
const (
	syncInterval    = 60 * time.Second
	syncMaxBackoff  = 15 * time.Minute
	syncDebounce    = 1500 * time.Millisecond
	syncLeaseTTL    = 3 * time.Minute
	syncLease       = "cloud-sync"
	maxPushRounds   = 3
	conflictSuffix  = " (conflict copy)"
	kvClock         = "sync.hlc"
	kvSyncedAccount = "sync.account"
	// kvSkippedNewer records the payloadVersion of the app that skipped
	// items written by a newer VetroLog. An app with a higher payloadVersion
	// downloads everything again once, so those items arrive after updating.
	kvSkippedNewer = "sync.skipped_newer"
)

// payloadVersion is the item format this app writes and understands. A
// variable only so tests can play a newer app.
var payloadVersion = 1

// Why an incoming item was not applied. Both are skipped and logged, and the
// pull moves on; any other error (the local database failing) stops the pull
// so the next run fetches the same changes again.
var (
	// errTooNew: written by a newer VetroLog (a newer format or a kind this
	// version doesn't know). Fetched again after updating.
	errTooNew = errors.New("written by a newer VetroLog; update to sync it")
	// errRefused: the item fails a check (doesn't decrypt, names another
	// record, is older than what this device has). Never applied.
	errRefused = errors.New("refused")
)

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, args...))
}

// kvRotationPending is set after removing a device that had the keys.
const kvRotationPending = "cloud.rotation_pending"

// itemNamespace derives server item ids for records whose local id is not
// a UUID (preference keys, connections imported from old versions).
var itemNamespace = uuid.MustParse("5b0c3f6e-6a43-4f4e-9c7a-6f1d2b7c9e10")

func itemIDFor(kind, localID string) string {
	if kind != localstore.KindPref {
		if u, err := uuid.Parse(localID); err == nil && u.String() == localID {
			return localID
		}
	}
	return uuid.NewSHA1(itemNamespace, []byte(kind+"/"+localID)).String()
}

var kindTypes = map[string]string{
	localstore.KindConnection: protocol.TypeConnection,
	localstore.KindSavedQuery: protocol.TypeSavedQuery,
	localstore.KindPref:       protocol.TypeSetting,
	localstore.KindWorkspace:  protocol.TypeWorkspaceState,
}

// workspaceInterval is how often open tabs upload on the automatic schedule.
const workspaceInterval = 5 * time.Minute

// kvConflicts lists conflict copies the user hasn't looked at yet.
const kvConflicts = "sync.conflicts"

func kindOfType(t string) string {
	for k, v := range kindTypes {
		if v == t {
			return k
		}
	}
	return ""
}

// payload is an item's plaintext, sealed in its envelope.
type payload struct {
	V       int             `json:"v"`
	Kind    string          `json:"kind"`
	LocalID string          `json:"local_id"`
	HLC     crypto.HLC      `json:"hlc"`
	Data    json.RawMessage `json:"data"`
}

func hlcString(h crypto.HLC) string {
	b, _ := json.Marshal(h)
	return string(b)
}

func parseHLC(s string) (crypto.HLC, bool) {
	var h crypto.HLC
	if s == "" || json.Unmarshal([]byte(s), &h) != nil {
		return h, false
	}
	return h, true
}

// EnableSync connects the engine to the local database. Local edits then
// schedule a sync.
func (s *Service) EnableSync(opts SyncOptions) {
	if !s.Available() || opts.DB == nil || opts.State == nil {
		return
	}
	s.mu.Lock()
	s.sync = &opts
	s.nudgeCh = make(chan struct{}, 1)
	s.leaseOwner = fmt.Sprintf("%d-%s", os.Getpid(), randomHex(4))
	s.mu.Unlock()
	opts.DB.SetOnWrite(s.Nudge)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Nudge asks for a sync soon (debounced).
func (s *Service) Nudge() {
	s.mu.Lock()
	ch := s.nudgeCh
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// RunSync syncs in the background until ctx ends: soon after local edits,
// every minute otherwise, backing off while the server is unreachable.
func (s *Service) RunSync(ctx context.Context) {
	s.mu.Lock()
	ch := s.nudgeCh
	opts := s.sync
	s.mu.Unlock()
	if ch == nil || opts == nil {
		return
	}
	defer func() { _ = opts.DB.ReleaseLease(syncLease, s.leaseOwner) }()
	wait := 2 * time.Second // first sync shortly after start
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-ch:
			timer.Stop()
			// Debounce bursts of edits.
			select {
			case <-ctx.Done():
				return
			case <-time.After(syncDebounce):
			}
		case <-timer.C:
		}
		err := s.syncOnce(ctx, true)
		switch {
		case errors.Is(err, api.ErrOffline):
			wait = min(max(wait*2, syncInterval), syncMaxBackoff)
		default:
			wait = syncInterval
		}
	}
}

// errNotReady means this device can't sync yet (the UI says why).
var errNotReady = errors.New("not ready to sync")

// SyncNow runs one sync: pull others' changes, push local ones. It returns
// nil without doing anything when this device can't sync yet, or another
// VetroLog process on this computer is syncing.
func (s *Service) SyncNow(ctx context.Context) error {
	return s.syncOnce(ctx, false)
}

// syncOnce is SyncNow; auto: on the background schedule (open tabs upload
// at most every workspaceInterval).
func (s *Service) syncOnce(ctx context.Context, auto bool) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.mu.Lock()
	opts := s.sync
	s.mu.Unlock()
	if opts == nil {
		return nil
	}
	s.op.Lock()
	defer s.op.Unlock()

	vault, err := s.syncVault(ctx)
	if errors.Is(err, errNotReady) || errors.Is(err, ErrNotSignedIn) {
		s.setSyncReady(false)
		return nil
	}
	if err != nil {
		s.syncDone(err)
		return err
	}
	s.setSyncReady(true)
	if ok, err := opts.DB.AcquireLease(syncLease, s.leaseOwner, syncLeaseTTL); err != nil || !ok {
		return err // another process syncs
	}
	s.mu.Lock()
	s.syncStatus.Syncing = true
	s.mu.Unlock()

	e := &engine{s: s, opts: opts, vault: vault, auto: auto}
	err = e.run(ctx)
	s.syncDone(err)
	return err
}

func (s *Service) setSyncReady(ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncStatus.Ready = ready
}

func (s *Service) syncDone(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncStatus.Syncing = false
	if err != nil {
		s.syncStatus.LastError = err.Error()
		return
	}
	now := s.now()
	s.syncStatus.LastSyncAt = &now
	s.syncStatus.LastError = ""
}

// syncVault checks this device may sync and returns the personal vault.
// Caller holds s.op.
func (s *Service) syncVault(ctx context.Context) (protocol.Vault, error) {
	s.mu.Lock()
	haveKeys := s.keys != nil
	s.mu.Unlock()
	if !haveKeys {
		if err := s.refreshKeys(ctx); err != nil {
			return protocol.Vault{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadSessionLocked() == nil || s.keys == nil {
		return protocol.Vault{}, ErrNotSignedIn
	}
	if s.activeLocked() != nil || !s.keys.SetupDone || !s.keys.RecoveryConfirmed || !s.unlockedLocked() {
		return protocol.Vault{}, errNotReady
	}
	for _, v := range s.keys.Vaults {
		if v.Kind == "personal" || len(s.keys.Vaults) == 1 {
			return v, nil
		}
	}
	return protocol.Vault{}, errNotReady
}

// engine is one sync run. The caller holds s.op.
type engine struct {
	s       *Service
	opts    *SyncOptions
	vault   protocol.Vault
	clock   *crypto.Clock
	seen    map[string]bool // items seen in a full resync
	applied int64
	// auto: a background run (open tabs upload at most every
	// workspaceInterval); conflicts: conflict copies made in this run.
	auto      bool
	conflicts int
}

func (e *engine) kv() *localstore.DB { return e.opts.DB }

func (e *engine) run(ctx context.Context) error {
	if err := e.checkAccount(ctx); err != nil {
		return err
	}
	if err := e.loadClock(ctx); err != nil {
		return err
	}
	defer e.saveClock(ctx)
	if err := e.resyncAfterUpdate(ctx); err != nil {
		return err
	}

	e.s.mu.Lock()
	rotate := e.s.rotatePend
	e.s.mu.Unlock()
	if rotate && !e.vault.Rotating {
		if err := e.beginRotation(ctx); err != nil {
			return err
		}
	}
	if err := e.pull(ctx); err != nil {
		return err
	}
	if e.vault.Rotating {
		if err := e.finishRotation(ctx); err != nil {
			return err
		}
	}
	for round := 0; round < maxPushRounds; round++ {
		conflicts, err := e.push(ctx)
		if err != nil {
			return err
		}
		if conflicts == 0 {
			break
		}
	}
	if e.applied > 0 {
		e.s.mu.Lock()
		e.s.syncStatus.Changes += e.applied
		e.s.mu.Unlock()
	}
	if e.conflicts > 0 {
		_, _ = e.s.conflicts(ctx, e.opts)
	}
	return nil
}

// checkAccount resets local sync state when a different account (or none
// before) is signed in, so everything uploads to the new account.
func (e *engine) checkAccount(ctx context.Context) error {
	e.s.mu.Lock()
	user := e.s.session.User.ID
	e.s.mu.Unlock()
	last, _, err := e.kv().GetKV(ctx, kvSyncedAccount)
	if err != nil {
		return err
	}
	if last == user {
		return nil
	}
	if err := e.opts.State.Reset(); err != nil {
		return err
	}
	return e.kv().SetKV(ctx, kvSyncedAccount, user)
}

// resyncAfterUpdate downloads everything again when an older version of this
// app skipped items it was too old to read, and this version is newer.
func (e *engine) resyncAfterUpdate(ctx context.Context) error {
	v, ok, err := e.kv().GetKV(ctx, kvSkippedNewer)
	if err != nil || !ok || v == "" {
		return err
	}
	if n, err := strconv.Atoi(v); err == nil && n >= payloadVersion {
		return nil // still the version that skipped them
	}
	if err := e.opts.State.SetSeq(e.vault.ID, 0); err != nil {
		return err
	}
	return e.kv().SetKV(ctx, kvSkippedNewer, "")
}

func (e *engine) loadClock(ctx context.Context) error {
	e.s.mu.Lock()
	node := e.s.session.Device.ID
	e.s.mu.Unlock()
	var last crypto.HLC
	if v, ok, err := e.kv().GetKV(ctx, kvClock); err != nil {
		return err
	} else if ok {
		last, _ = parseHLC(v)
	}
	e.clock = crypto.NewClock(node, last)
	return nil
}

func (e *engine) saveClock(ctx context.Context) {
	_ = e.kv().SetKV(ctx, kvClock, hlcString(e.clock.Last()))
}

func (e *engine) key(version int) (crypto.VaultKey, bool) {
	return e.s.VaultKey(e.vault.ID, uint32(version))
}

// ---- pull -----------------------------------------------------------------

func (e *engine) pull(ctx context.Context) error {
	since, err := e.opts.State.Seq(e.vault.ID)
	if err != nil {
		return err
	}
	for {
		var ch *protocol.Changes
		err := e.s.call(ctx, func(access string) (err error) {
			ch, err = e.s.api.Changes(ctx, access, e.vault.ID, since)
			return err
		})
		if api.IsCode(err, protocol.CodeResyncRequired) && since != 0 {
			since, e.seen = 0, map[string]bool{}
			continue
		}
		if err != nil {
			return err
		}
		e.vault.Rotating = ch.Rotating
		if ch.CurrentKeyVersion != e.vault.CurrentKeyVersion {
			e.vault.CurrentKeyVersion = ch.CurrentKeyVersion
			if _, ok := e.key(ch.CurrentKeyVersion); !ok {
				if err := e.s.refreshKeys(ctx); err != nil {
					return err
				}
			}
		}
		for _, it := range ch.Items {
			if e.seen != nil {
				e.seen[it.ID] = true
			}
			err := e.applyRemote(ctx, it)
			switch {
			case err == nil:
			case errors.Is(err, errTooNew):
				log.Printf("[Sync] skipped item %s until VetroLog is updated", it.ID)
				if err := e.kv().SetKV(ctx, kvSkippedNewer, strconv.Itoa(payloadVersion)); err != nil {
					return err
				}
			case errors.Is(err, errRefused):
				log.Printf("[Sync] refused item %s: %v", it.ID, err)
			default:
				// The position is not saved: the next run fetches these
				// changes again (applying one twice changes nothing).
				return fmt.Errorf("applying a change from another device: %w", err)
			}
		}
		since = ch.Seq
		if !ch.More {
			break
		}
	}
	if e.seen != nil {
		if err := e.dropUnseen(); err != nil {
			return err
		}
		e.seen = nil
	}
	return e.opts.State.SetSeq(e.vault.ID, since)
}

// dropUnseen removes, after a full resync, local records whose items no
// longer exist on the server (their deletion was purged there).
func (e *engine) dropUnseen() error {
	items, err := e.opts.State.List(e.vault.ID)
	if err != nil {
		return err
	}
	for _, st := range items {
		if e.seen[st.ItemID] {
			continue
		}
		if src := e.opts.Sources[st.Kind]; src != nil {
			if local, err := src.SyncGet(st.LocalID); err == nil && local != nil && !local.Dirty && !local.Deleted {
				if ok, _, _ := src.SyncApply(localstore.SyncRecord{Kind: st.Kind, ID: st.LocalID, Deleted: true}, local.UpdatedAt, false); ok {
					e.applied++
				}
			}
		}
		if err := e.opts.State.Delete(st.ItemID); err != nil {
			return err
		}
	}
	return nil
}

// open decrypts and checks an item from the server.
func (e *engine) open(it protocol.Item) (*payload, error) {
	vk, ok := e.key(it.KeyVersion)
	if !ok {
		return nil, refused("no key for version %d", it.KeyVersion)
	}
	plain, err := crypto.OpenItem(vk, crypto.ItemRef{VaultID: e.vault.ID, ItemID: it.ID, ItemType: it.Type}, it.Ciphertext)
	if err != nil {
		return nil, refused("%v", err)
	}
	var p payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, refused("damaged payload: %v", err)
	}
	if p.V > payloadVersion || (kindOfType(it.Type) == "" && kindTypes[p.Kind] == "") {
		// A newer format, or a type and kind this version doesn't know.
		// The envelope's binding to the item type checks out (it decrypted),
		// so this is not tampering.
		return nil, errTooNew
	}
	// The item id and type are bound to the content, so the server can't
	// move one record's content onto another.
	if p.Kind == "" || kindTypes[p.Kind] != it.Type || itemIDFor(p.Kind, p.LocalID) != it.ID {
		return nil, refused("item does not match its content")
	}
	return &p, nil
}

func (e *engine) applyRemote(ctx context.Context, it protocol.Item) error {
	st, err := e.opts.State.Item(it.ID)
	if err != nil {
		return err
	}
	if it.Deleted {
		return e.applyRemoteDelete(st, it)
	}
	p, err := e.open(it)
	if err != nil {
		return err
	}
	if st != nil {
		if st.LocalID != p.LocalID || st.Kind != p.Kind {
			return refused("item changed identity")
		}
		// Refuse a version older than one already seen: the server replaying
		// history (rollback).
		if prev, ok := parseHLC(st.HLC); ok && p.HLC.Compare(prev) < 0 {
			return refused("older than the version already synced (rollback)")
		}
	}
	if err := e.clock.Observe(p.HLC); err != nil {
		return refused("%v", err)
	}
	src := e.opts.Sources[p.Kind]
	if src == nil {
		return nil // a kind this version doesn't sync
	}
	local, err := src.SyncGet(p.LocalID)
	if err != nil {
		return err
	}
	state := localstore.SyncItem{ItemID: it.ID, VaultID: e.vault.ID, Kind: p.Kind, LocalID: p.LocalID,
		Rev: it.Rev, HLC: hlcString(p.HLC), Base: p.Data}

	switch {
	case local == nil || !local.Dirty:
		data := p.Data
		var expect int64
		if local != nil {
			expect = local.UpdatedAt
			if !local.Deleted {
				if data, err = withDeviceLocal(p.Kind, local.Data, p.Data); err != nil {
					return err
				}
			}
		}
		if local == nil || local.Deleted || !sameContent(local.Data, data) {
			ok, _, err := src.SyncApply(localstore.SyncRecord{Kind: p.Kind, ID: p.LocalID, Data: data}, expect, false)
			if err != nil {
				return err
			}
			if !ok {
				return nil // edited here meanwhile: merged on the next run
			}
			e.applied++
		}
	case local.Deleted:
		// Deleted here, edited there: the edit wins (nothing is lost).
		ok, _, err := src.SyncApply(localstore.SyncRecord{Kind: p.Kind, ID: p.LocalID, Data: p.Data}, local.UpdatedAt, false)
		if err != nil || !ok {
			return err
		}
		e.applied++
	case sameContent(local.Data, p.Data):
		// Both sides agree (e.g. our own write whose answer was lost).
		if err := src.SyncMarkClean(p.LocalID, local.UpdatedAt); err != nil {
			return err
		}
	default:
		if err := e.merge(ctx, src, st, local, p); err != nil {
			return err
		}
	}
	return e.opts.State.Put(state)
}

// merge combines a local edit with a remote one; the result stays dirty and
// is pushed with the remote revision as its base.
func (e *engine) merge(ctx context.Context, src Source, st *localstore.SyncItem, local *localstore.SyncRecord, p *payload) error {
	var base json.RawMessage
	if st != nil {
		base = st.Base
	}
	localNewer := local.UpdatedAt > p.HLC.Wall
	merged, conflicts, err := mergeRecords(p.Kind, base, local.Data, p.Data, localNewer)
	if err != nil {
		return err
	}
	if p.Kind == localstore.KindSavedQuery && contains(conflicts, "query") {
		// Two different edits of the same SQL: keep both.
		if err := e.conflictCopy(src, local, p); err != nil {
			return err
		}
		merged, _, err = mergeRecords(p.Kind, base, local.Data, p.Data, false)
		if err != nil {
			return err
		}
	}
	ok, _, err := src.SyncApply(localstore.SyncRecord{Kind: p.Kind, ID: p.LocalID, Data: merged}, local.UpdatedAt, true)
	if err != nil {
		return err
	}
	if ok {
		e.applied++
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// conflictCopy saves the local version of a saved query as a new one.
func (e *engine) conflictCopy(src Source, local *localstore.SyncRecord, p *payload) error {
	var q map[string]any
	if err := json.Unmarshal(local.Data, &q); err != nil {
		return err
	}
	id := uuid.Must(uuid.NewV7()).String()
	q["id"] = id
	if name, _ := q["name"].(string); !strings.HasSuffix(name, conflictSuffix) {
		q["name"] = name + conflictSuffix
	}
	data, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if _, _, err = src.SyncApply(localstore.SyncRecord{Kind: p.Kind, ID: id, Data: data}, 0, true); err != nil {
		return err
	}
	e.conflicts++
	name, _ := q["name"].(string)
	return addConflict(context.Background(), e.kv(), Conflict{Kind: p.Kind, ID: id, OriginalID: local.ID, Name: name, At: e.s.now()})
}

func (e *engine) applyRemoteDelete(st *localstore.SyncItem, it protocol.Item) error {
	if st == nil {
		return nil // never had it
	}
	st.Rev = it.Rev
	src := e.opts.Sources[st.Kind]
	if src != nil {
		local, err := src.SyncGet(st.LocalID)
		if err != nil {
			return err
		}
		if local != nil && !local.Deleted {
			if local.Dirty {
				// Edited here, deleted there: keep the edit; it is uploaded
				// again as a new version.
				st.Base = nil
				return e.opts.State.Put(*st)
			}
			ok, _, err := src.SyncApply(localstore.SyncRecord{Kind: st.Kind, ID: st.LocalID, Deleted: true}, local.UpdatedAt, false)
			if err != nil {
				return err
			}
			if ok {
				e.applied++
			}
		}
	}
	st.Base = nil
	return e.opts.State.Put(*st)
}

// ---- push -----------------------------------------------------------------

type pending struct {
	rec   localstore.SyncRecord
	write protocol.Write
	hlc   crypto.HLC
}

// push uploads local changes; it returns how many hit a conflict (merged
// and to be pushed again).
func (e *engine) push(ctx context.Context) (int, error) {
	vk, ok := e.key(e.vault.CurrentKeyVersion)
	if !ok {
		return 0, ErrLocked
	}
	var todo []pending
	pushedWorkspace := false
	defer func() {
		if pushedWorkspace {
			e.s.mu.Lock()
			e.s.workspacePushedAt = e.s.now()
			e.s.mu.Unlock()
		}
	}()
	for kind, src := range e.opts.Sources {
		recs, err := src.SyncRecords(true)
		if err != nil {
			return 0, err
		}
		for _, rec := range recs {
			if kind == localstore.KindWorkspace {
				if e.skipWorkspace() {
					continue
				}
				pushedWorkspace = true
			}
			itemID := itemIDFor(kind, rec.ID)
			st, err := e.opts.State.Item(itemID)
			if err != nil {
				return 0, err
			}
			var base int64
			if st != nil {
				base = st.Rev
			}
			if rec.Deleted && (st == nil || st.Base == nil) {
				// Never uploaded, or already deleted there.
				if err := src.SyncMarkClean(rec.ID, rec.UpdatedAt); err != nil {
					return 0, err
				}
				continue
			}
			w := protocol.Write{ID: itemID, Type: kindTypes[kind], BaseRev: base, KeyVersion: int(vk.Version), Deleted: rec.Deleted}
			hlc := e.clock.Now()
			if !rec.Deleted {
				plain, err := json.Marshal(payload{V: payloadVersion, Kind: kind, LocalID: rec.ID, HLC: hlc, Data: rec.Data})
				if err != nil {
					return 0, err
				}
				if w.Ciphertext, err = crypto.SealItem(vk, crypto.ItemRef{VaultID: e.vault.ID, ItemID: itemID, ItemType: w.Type}, plain); err != nil {
					return 0, err
				}
			}
			todo = append(todo, pending{rec: rec, write: w, hlc: hlc})
		}
	}

	conflicts := 0
	for start := 0; start < len(todo); {
		end, size := start, 0
		for end < len(todo) && end-start < protocol.MaxBatchWrites && (end == start || size+len(todo[end].write.Ciphertext) <= protocol.MaxBatchBytes) {
			size += len(todo[end].write.Ciphertext)
			end++
		}
		n, err := e.pushBatch(ctx, todo[start:end])
		if err != nil {
			return conflicts, err
		}
		conflicts += n
		start = end
	}
	return conflicts, nil
}

// skipWorkspace: on the automatic schedule, open tabs upload at most every
// workspaceInterval.
func (e *engine) skipWorkspace() bool {
	if !e.auto {
		return false
	}
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	return e.s.now().Sub(e.s.workspacePushedAt) < workspaceInterval
}

func (e *engine) pushBatch(ctx context.Context, batch []pending) (int, error) {
	req := protocol.BatchRequest{Writes: make([]protocol.Write, len(batch))}
	for i, p := range batch {
		req.Writes[i] = p.write
	}
	idem := randomHex(16)
	var res *protocol.BatchResult
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		err = e.s.call(ctx, func(access string) (err error) {
			res, err = e.s.api.Batch(ctx, access, e.vault.ID, idem, req)
			return err
		})
		if !errors.Is(err, api.ErrOffline) {
			break
		}
	}
	if api.IsCode(err, protocol.CodeStaleKeyVersion) {
		// The key rotated under us: pick up the new key; the next run
		// re-encrypts.
		_ = e.s.refreshKeys(ctx)
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	conflicts := 0
	for i, r := range res.Results {
		p := batch[i]
		src := e.opts.Sources[p.rec.Kind]
		if r.Conflict {
			conflicts++
			if r.Current == nil {
				// Gone from the server (purged): upload as new next round.
				if err := e.opts.State.Delete(p.write.ID); err != nil {
					return conflicts, err
				}
				continue
			}
			if err := e.applyRemote(ctx, *r.Current); err != nil {
				log.Printf("[Sync] conflict on %s: %v", p.write.ID, err)
			}
			continue
		}
		st := localstore.SyncItem{ItemID: p.write.ID, VaultID: e.vault.ID, Kind: p.rec.Kind, LocalID: p.rec.ID,
			Rev: r.Rev, HLC: hlcString(p.hlc), Base: p.rec.Data}
		if p.rec.Deleted {
			st.Base = nil
		}
		if err := e.opts.State.Put(st); err != nil {
			return conflicts, err
		}
		if err := src.SyncMarkClean(p.rec.ID, p.rec.UpdatedAt); err != nil {
			return conflicts, err
		}
	}
	return conflicts, nil
}

// ---- key rotation -----------------------------------------------------------

// beginRotation replaces the vault key after a device was removed: the new
// key goes to every remaining device and the recovery key.
func (e *engine) beginRotation(ctx context.Context) error {
	if err := e.s.refreshKeys(ctx); err != nil {
		return err
	}
	s := e.s
	s.mu.Lock()
	dk, err := s.deviceKeysLocked()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	keys := s.keys
	user := s.session.User.ID
	var vault protocol.Vault
	for _, v := range keys.Vaults {
		if v.ID == e.vault.ID {
			vault = v
		}
	}
	cur, ok := s.vaultKeys[vault.ID][uint32(vault.CurrentKeyVersion)]
	type target struct {
		id, typ string
		pub     []byte
	}
	var targets []target
	for _, d := range keys.Devices {
		if d.Status != protocol.DeviceActive {
			continue
		}
		fp := crypto.Fingerprint(d.EncPublicKey, d.SignPublicKey)
		if d.ID != s.session.Device.ID && s.pin(ctx, d.ID, fp, true) {
			s.mu.Unlock()
			return fmt.Errorf("the security code of device %q changed; remove it before sync can continue", d.Name)
		}
		targets = append(targets, target{d.ID, protocol.GranteeDevice, d.EncPublicKey})
	}
	if len(keys.RecoveryKEMPublicKey) > 0 {
		targets = append(targets, target{user, protocol.GranteeRecovery, keys.RecoveryKEMPublicKey})
	}
	s.mu.Unlock()
	if !ok {
		return ErrLocked
	}
	if vault.Rotating {
		e.vault = vault
		return nil
	}
	next, err := crypto.NewVaultKey(cur.Version + 1)
	if err != nil {
		return err
	}
	req := protocol.RotationBeginRequest{NewKeyVersion: int(next.Version)}
	for _, t := range targets {
		g, err := s.wrap(dk, t.pub, next, vault.ID, t.typ, t.id)
		if err != nil {
			return err
		}
		req.Grants = append(req.Grants, g)
	}
	if req.Chain, err = crypto.SealItem(next, chainRef(vault.ID, cur.Version), cur.Bytes()); err != nil {
		return err
	}
	err = s.call(ctx, func(access string) error { return s.api.BeginRotation(ctx, access, vault.ID, req) })
	if err != nil && !api.IsCode(err, protocol.CodeRotationInProgress) {
		return err
	}
	s.mu.Lock()
	s.rotatePend = false
	s.mu.Unlock()
	if s.opts.KV != nil {
		_ = s.opts.KV.SetKV(ctx, kvRotationPending, "0")
	}
	if err := s.refreshKeys(ctx); err != nil {
		return err
	}
	e.vault.CurrentKeyVersion, e.vault.Rotating = int(next.Version), true
	return nil
}

// finishRotation re-encrypts every item still under an older key, then
// ends the rotation. Any device holding the new key can do it, so an
// interrupted rotation is finished by whichever device syncs next.
func (e *engine) finishRotation(ctx context.Context) error {
	vk, ok := e.key(e.vault.CurrentKeyVersion)
	if !ok {
		return nil // this device doesn't have the new key yet
	}
	var since int64
	var old []protocol.Item
	for {
		var ch *protocol.Changes
		err := e.s.call(ctx, func(access string) (err error) {
			ch, err = e.s.api.Changes(ctx, access, e.vault.ID, since)
			return err
		})
		if err != nil {
			return err
		}
		for _, it := range ch.Items {
			if !it.Deleted && it.KeyVersion < e.vault.CurrentKeyVersion {
				old = append(old, it)
			}
		}
		since = ch.Seq
		if !ch.More {
			break
		}
	}
	for start := 0; start < len(old); start += protocol.MaxBatchWrites / 4 {
		chunk := old[start:min(start+protocol.MaxBatchWrites/4, len(old))]
		req := protocol.BatchRequest{}
		for _, it := range chunk {
			oldKey, ok := e.key(it.KeyVersion)
			if !ok {
				return fmt.Errorf("missing old key version %d", it.KeyVersion)
			}
			ref := crypto.ItemRef{VaultID: e.vault.ID, ItemID: it.ID, ItemType: it.Type}
			plain, err := crypto.OpenItem(oldKey, ref, it.Ciphertext)
			if err != nil {
				return fmt.Errorf("could not re-encrypt item %s: %w", it.ID, err)
			}
			ct, err := crypto.SealItem(vk, ref, plain)
			if err != nil {
				return err
			}
			req.Writes = append(req.Writes, protocol.Write{ID: it.ID, Type: it.Type, BaseRev: it.Rev, KeyVersion: int(vk.Version), Ciphertext: ct})
		}
		var res *protocol.BatchResult
		if err := e.s.call(ctx, func(access string) (err error) {
			res, err = e.s.api.Batch(ctx, access, e.vault.ID, randomHex(16), req)
			return err
		}); err != nil {
			return err
		}
		for _, r := range res.Results {
			if r.Conflict {
				return nil // changed meanwhile; the next run picks it up
			}
		}
	}
	err := e.s.call(ctx, func(access string) error { return e.s.api.CommitRotation(ctx, access, e.vault.ID) })
	if api.IsCode(err, protocol.CodeRotationIncomplete) {
		return nil
	}
	if err != nil {
		return err
	}
	e.vault.Rotating = false
	return e.s.refreshKeys(ctx)
}
