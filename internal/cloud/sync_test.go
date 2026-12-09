package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"vetrolog/cloud/cloudtest"
	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/crypto"
	"vetrolog/internal/db/types"
	"vetrolog/internal/localstore"
)

// device is one app install: its own secrets and local database.
type device struct {
	*client
	db      *localstore.DB
	conns   *localstore.ConnectionRepo
	queries *localstore.SavedQueryRepo
	prefs   *localstore.PrefsRepo
}

func newDevice(t *testing.T, srv *cloudtest.Server) *device {
	t.Helper()
	dir := t.TempDir()
	c := newClient(t, srv, filepath.Join(dir, "keys"))
	db, err := localstore.Open(filepath.Join(dir, "vetrolog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	key := bytes.Repeat([]byte{9}, 32)
	d := &device{client: c, db: db, queries: localstore.NewSavedQueryRepo(db)}
	if d.conns, err = localstore.NewConnectionRepo(db, key); err != nil {
		t.Fatal(err)
	}
	if d.prefs, err = localstore.NewPrefsRepo(db, key); err != nil {
		t.Fatal(err)
	}
	state, err := localstore.NewSyncState(db, key)
	if err != nil {
		t.Fatal(err)
	}
	c.svc.opts.KV = db
	c.svc.EnableSync(SyncOptions{DB: db, State: state, Sources: map[string]Source{
		localstore.KindConnection: d.conns,
		localstore.KindSavedQuery: d.queries,
		localstore.KindPref:       d.prefs,
	}})
	return d
}

func (d *device) sync() {
	d.t.Helper()
	if err := d.svc.SyncNow(context.Background()); err != nil {
		d.t.Fatalf("sync: %v", err)
	}
}

func (d *device) conn(id string) *types.ConnectionConfig {
	d.t.Helper()
	c, err := d.conns.Get(id)
	if err != nil && strings.Contains(err.Error(), "not found") {
		return nil
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return c
}

// twoDevices: an account with encryption set up on a laptop and a desktop
// approved by it.
func twoDevices(t *testing.T) (*cloudtest.Server, *device, *device) {
	t.Helper()
	ctx := context.Background()
	srv := cloudtest.Start(t)
	laptop := newDevice(t, srv)
	laptop.signIn("ann")
	rk, err := laptop.svc.SetupEncryption(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := laptop.svc.ConfirmRecoveryKey(ctx, rk); err != nil {
		t.Fatal(err)
	}
	desktop := newDevice(t, srv)
	st := desktop.signIn("ann")
	if err := laptop.svc.ApproveDevice(ctx, st.Device.ID, st.Device.Fingerprint); err != nil {
		t.Fatal(err)
	}
	mustRefresh(t, desktop.svc)
	return srv, laptop, desktop
}

func pgConn(name string) *types.ConnectionConfig {
	return &types.ConnectionConfig{
		Name: name, Engine: types.EnginePostgres, Host: "db.internal", Port: 5432, User: "app", Password: "s3cret-" + name,
		Database: "app", Environment: "staging",
		SSH: &types.SSHTunnelConfig{Enabled: true, Host: "bastion", Port: 22, User: "ops", AuthMethod: "private_key",
			PrivateKey: "/Users/ann/.ssh/id_ed25519", Passphrase: "pp"},
	}
}

func TestSyncBetweenDevices(t *testing.T) {
	srv, laptop, desktop := twoDevices(t)

	// Nothing syncs before the recovery key is confirmed / device approved:
	// covered by twoDevices; now both are ready.
	sum, err := laptop.conns.Save(pgConn("orders"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := laptop.queries.Save(localstore.SavedQuery{Name: "Top orders", Query: "SELECT * FROM orders"})
	if err != nil {
		t.Fatal(err)
	}
	if err := laptop.prefs.Set(localstore.PrefAppearance, json.RawMessage(`{"at":1,"value":"dark"}`)); err != nil {
		t.Fatal(err)
	}
	if err := laptop.prefs.Set(localstore.PrefSettingsAI, json.RawMessage(`{"apiKey":"sk-never-synced"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.conns.Save(&types.ConnectionConfig{Name: "local file", Engine: types.EngineSQLite, FilePath: "/tmp/x.db"}); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync()

	got := desktop.conn(sum.ID)
	if got == nil || got.Password != "s3cret-orders" || got.Host != "db.internal" || got.SSH == nil || got.SSH.PrivateKey != "/Users/ann/.ssh/id_ed25519" {
		t.Fatalf("connection on desktop: %+v", got)
	}
	if list, _ := desktop.conns.ListSummaries(); len(list) != 1 {
		t.Fatalf("desktop has %d connections (the SQLite one must stay local)", len(list))
	}
	if qs, _ := desktop.queries.List(); len(qs) != 1 || qs[0].ID != q.ID || qs[0].Query != "SELECT * FROM orders" {
		t.Fatalf("queries on desktop: %+v", qs)
	}
	if v, _ := desktop.prefs.Get(localstore.PrefAppearance); string(v) != `{"at":1,"value":"dark"}` {
		t.Fatalf("appearance on desktop: %s", v)
	}
	if v, _ := desktop.prefs.Get(localstore.PrefSettingsAI); v != nil {
		t.Fatal("AI settings (API keys) synced")
	}
	if st := desktop.svc.Status(); !st.Sync.Ready || st.Sync.Changes < 3 || st.Sync.LastSyncAt == nil {
		t.Fatalf("desktop sync status: %+v", st.Sync)
	}

	// The server only ever saw ciphertext.
	assertNoPlaintext(t, srv, laptop, "s3cret-orders", "db.internal", "SELECT * FROM orders", "Top orders")

	// Concurrent edits of different fields merge; this device's key path
	// stays its own.
	c := desktop.conn(sum.ID)
	c.Host, c.SSH.PrivateKey = "db2.internal", "/home/dev/.ssh/work"
	if _, err := desktop.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	c = laptop.conn(sum.ID)
	c.Name = "Orders (staging)"
	if _, err := laptop.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync() // conflict: merged here
	laptop.sync()
	for name, d := range map[string]*device{"laptop": laptop, "desktop": desktop} {
		c := d.conn(sum.ID)
		if c.Name != "Orders (staging)" || c.Host != "db2.internal" || c.Password != "s3cret-orders" {
			t.Errorf("%s after merge: %+v", name, c)
		}
	}
	if p := laptop.conn(sum.ID).SSH.PrivateKey; p != "/Users/ann/.ssh/id_ed25519" {
		t.Errorf("laptop's key path replaced by the desktop's: %s", p)
	}
	if p := desktop.conn(sum.ID).SSH.PrivateKey; p != "/home/dev/.ssh/work" {
		t.Errorf("desktop's key path lost: %s", p)
	}

	// Two different edits of the same SQL: both kept.
	lq := q
	lq.Query = "SELECT * FROM orders WHERE paid"
	if _, err := laptop.queries.Save(lq); err != nil {
		t.Fatal(err)
	}
	dq := q
	dq.Query = "SELECT * FROM orders LIMIT 10"
	if _, err := desktop.queries.Save(dq); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync()
	laptop.sync()
	for name, d := range map[string]*device{"laptop": laptop, "desktop": desktop} {
		qs, _ := d.queries.List()
		texts := map[string]bool{}
		for _, q := range qs {
			texts[q.Query] = true
		}
		if len(qs) != 2 || !texts["SELECT * FROM orders WHERE paid"] || !texts["SELECT * FROM orders LIMIT 10"] {
			t.Errorf("%s queries after a conflicting edit: %+v", name, qs)
		}
	}

	// Deletes travel too.
	if err := desktop.conns.Delete(sum.ID); err != nil {
		t.Fatal(err)
	}
	desktop.sync()
	laptop.sync()
	if laptop.conn(sum.ID) != nil {
		t.Fatal("delete did not reach the laptop")
	}

	// A quiet sync changes nothing.
	before := laptop.svc.Status().Sync.Changes
	laptop.sync()
	desktop.sync()
	if laptop.svc.Status().Sync.Changes != before {
		t.Fatal("an idle sync applied changes")
	}
}

// assertNoPlaintext reads everything the server stores for the vault.
func assertNoPlaintext(t *testing.T, srv *cloudtest.Server, d *device, secrets ...string) {
	t.Helper()
	ctx := context.Background()
	vault, _ := d.svc.syncVault(ctx)
	var ch *protocol.Changes
	d.svc.op.Lock()
	err := d.svc.call(ctx, func(access string) (err error) {
		ch, err = d.svc.api.Changes(ctx, access, vault.ID, 0)
		return err
	})
	d.svc.op.Unlock()
	if err != nil || len(ch.Items) == 0 {
		t.Fatalf("changes: %v", err)
	}
	for _, it := range ch.Items {
		for _, s := range secrets {
			if bytes.Contains(it.Ciphertext, []byte(s)) {
				t.Fatalf("server stores %q in plain text", s)
			}
		}
	}
}

// A server replaying an older version of an item is refused.
func TestSyncRefusesRollback(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	sum, _ := laptop.conns.Save(pgConn("billing"))
	laptop.sync()
	c := laptop.conn(sum.ID)
	c.Host = "new.internal"
	if _, err := laptop.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync()

	vault, _ := desktop.svc.syncVault(ctx)
	var versions []protocol.ItemVersion
	desktop.svc.op.Lock()
	_ = desktop.svc.call(ctx, func(access string) (err error) {
		versions, err = desktop.svc.api.Versions(ctx, access, vault.ID, sum.ID)
		return err
	})
	desktop.svc.op.Unlock()
	if len(versions) != 2 {
		t.Fatalf("history has %d versions", len(versions))
	}
	old := versions[1]
	e := &engine{s: desktop.svc, opts: desktop.svc.sync, vault: vault}
	if err := e.loadClock(ctx); err != nil {
		t.Fatal(err)
	}
	err := e.applyRemote(ctx, protocol.Item{ID: sum.ID, Type: protocol.TypeConnection, Rev: 99, KeyVersion: old.KeyVersion, Ciphertext: old.Ciphertext})
	if err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("replayed old version: %v", err)
	}
	if desktop.conn(sum.ID).Host != "new.internal" {
		t.Fatal("old version applied")
	}
	// Content moved onto another item id is refused too.
	other, _ := laptop.conns.Save(pgConn("other"))
	laptop.sync()
	err = e.applyRemote(ctx, protocol.Item{ID: other.ID, Type: protocol.TypeConnection, Rev: 100, KeyVersion: old.KeyVersion, Ciphertext: old.Ciphertext})
	if err == nil {
		t.Fatal("content of one item accepted under another id")
	}
	// A correctly sealed item that claims to be a different local record
	// (e.g. a buggy or hostile client in the account) is refused too.
	vk, ok := desktop.svc.VaultKey(vault.ID, uint32(old.KeyVersion))
	if !ok {
		t.Fatal("no vault key")
	}
	plain, _ := json.Marshal(payload{V: payloadVersion, Kind: localstore.KindConnection, LocalID: other.ID, HLC: e.clock.Now(), Data: json.RawMessage(`{"name":"x"}`)})
	ct, err := crypto.SealItem(vk, crypto.ItemRef{VaultID: vault.ID, ItemID: sum.ID, ItemType: protocol.TypeConnection}, plain)
	if err != nil {
		t.Fatal(err)
	}
	err = e.applyRemote(ctx, protocol.Item{ID: sum.ID, Type: protocol.TypeConnection, Rev: 101, KeyVersion: old.KeyVersion, Ciphertext: ct})
	if err == nil || desktop.conn(sum.ID).Name == "x" || desktop.conn(other.ID) != nil && desktop.conn(other.ID).Name == "x" {
		t.Fatalf("item claiming another record: %v", err)
	}
}

// Removing a device rotates the vault key; remaining and new devices keep
// syncing, and old items stay readable.
func TestRevokeRotatesKey(t *testing.T) {
	srv, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	sum, _ := laptop.conns.Save(pgConn("payments"))
	laptop.sync()
	desktop.sync()

	deskID := desktop.svc.Status().Device.ID
	rotate, err := laptop.svc.RevokeDevice(ctx, deskID)
	if err != nil || !rotate {
		t.Fatalf("revoke: %v %v", rotate, err)
	}
	laptop.sync() // begins the rotation, re-encrypts, commits
	laptop.svc.mu.Lock()
	v := laptop.svc.keys.Vaults[0]
	laptop.svc.mu.Unlock()
	if v.CurrentKeyVersion != 2 || v.Rotating || laptop.svc.Status().RotationPending {
		t.Fatalf("after rotation: %+v pending=%v", v, laptop.svc.Status().RotationPending)
	}
	if err := desktop.svc.SyncNow(ctx); err != nil {
		t.Logf("revoked device sync: %v", err)
	}
	if desktop.svc.Status().SignedIn {
		t.Fatal("revoked device still signed in")
	}

	// A new device, approved after the rotation, reads the old data.
	spare := newDevice(t, srv)
	st := spare.signIn("ann")
	if err := laptop.svc.ApproveDevice(ctx, st.Device.ID, st.Device.Fingerprint); err != nil {
		t.Fatal(err)
	}
	mustRefresh(t, spare.svc)
	spare.sync()
	if c := spare.conn(sum.ID); c == nil || c.Password != "s3cret-payments" {
		t.Fatalf("new device after rotation: %+v", c)
	}
	if _, ok := spare.svc.VaultKey(v.ID, 1); !ok {
		t.Fatal("old key version not recovered from the key chain")
	}
	c := spare.conn(sum.ID)
	c.Port = 6432
	if _, err := spare.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	spare.sync()
	laptop.sync()
	if laptop.conn(sum.ID).Port != 6432 {
		t.Fatal("edit after rotation did not sync")
	}
}

// Sync does nothing until the recovery key is confirmed.
func TestNoSyncBeforeRecoveryConfirmed(t *testing.T) {
	srv := cloudtest.Start(t)
	ctx := context.Background()
	d := newDevice(t, srv)
	d.signIn("cy")
	if _, err := d.svc.SetupEncryption(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.conns.Save(pgConn("x")); err != nil {
		t.Fatal(err)
	}
	d.sync()
	if st := d.svc.Status(); st.Sync.Ready || st.Sync.LastSyncAt != nil {
		t.Fatalf("synced before the recovery key was confirmed: %+v", st.Sync)
	}
}
