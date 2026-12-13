package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

	workspaces *localstore.WorkspaceRepo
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
	if d.workspaces, err = localstore.NewWorkspaceRepo(db, key, d.prefs, c.svc.DeviceID); err != nil {
		t.Fatal(err)
	}
	c.svc.opts.KV = db
	c.svc.EnableSync(SyncOptions{DB: db, State: state, Sources: map[string]Source{
		localstore.KindConnection: d.conns,
		localstore.KindSavedQuery: d.queries,
		localstore.KindPref:       d.prefs,
		localstore.KindWorkspace:  d.workspaces,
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

// query returns a saved query by id, or nil.
func (d *device) query(id string) *localstore.SavedQuery {
	d.t.Helper()
	list, err := d.queries.List()
	if err != nil {
		d.t.Fatal(err)
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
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
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("replayed old version: %v", err)
	}
	if desktop.conn(sum.ID).Host != "new.internal" {
		t.Fatal("old version applied")
	}
	// Content moved onto another item id is refused too.
	other, _ := laptop.conns.Save(pgConn("other"))
	laptop.sync()
	err = e.applyRemote(ctx, protocol.Item{ID: other.ID, Type: protocol.TypeConnection, Rev: 100, KeyVersion: old.KeyVersion, Ciphertext: old.Ciphertext})
	if !errors.Is(err, errRefused) {
		t.Fatalf("content of one item accepted under another id: %v", err)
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

// Each device publishes its open tabs; the others offer to continue from
// them, and never replace their own tabs.
func TestContinueFromAnotherDevice(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	huge := strings.Repeat("x", 20<<10)
	tabs := `{"at":5,"value":{"tabs":[{"id":"a","title":"Orders","query":"SELECT 1","databaseId":"db1"},` +
		`{"id":"b","title":"Huge","query":"` + huge + `"},{"id":"c","title":"Users","query":"SELECT 2"}],"activeTabId":"c"}}`
	if err := laptop.prefs.Set(localstore.PrefWorkspaceDesktop, json.RawMessage(tabs)); err != nil {
		t.Fatal(err)
	}
	mine := `{"at":1,"value":{"tabs":[{"id":"z","title":"Mine","query":"SELECT 9"}],"activeTabId":"z"}}`
	if err := desktop.prefs.Set(localstore.PrefWorkspaceWeb, json.RawMessage(mine)); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync()
	laptop.sync()

	ws, err := desktop.svc.Workspaces()
	if err != nil || len(ws) != 1 {
		t.Fatalf("desktop sees %d workspaces: %v", len(ws), err)
	}
	w := ws[0]
	if w.DeviceName != laptop.svc.Status().Device.Name || w.Surface != "desktop" || len(w.Tabs) != 2 || w.Omitted != 1 ||
		w.Tabs[0].Query != "SELECT 1" || w.Tabs[0].DatabaseID != "db1" || w.Tabs[w.Active].Title != "Users" {
		t.Fatalf("laptop's workspace on the desktop: %+v", w)
	}
	if v, _ := desktop.prefs.Get(localstore.PrefWorkspaceWeb); string(v) != mine {
		t.Fatalf("desktop's own tabs changed: %s", v)
	}
	if ws, _ := laptop.svc.Workspaces(); len(ws) != 1 || ws[0].Tabs[0].Title != "Mine" {
		t.Fatalf("laptop sees: %+v", ws)
	}

	// The background schedule uploads tabs at most every few minutes:
	// they change with every keystroke.
	next := `{"at":6,"value":{"tabs":[{"id":"a","title":"Orders","query":"SELECT 3"}],"activeTabId":"a"}}`
	if err := laptop.prefs.Set(localstore.PrefWorkspaceDesktop, json.RawMessage(next)); err != nil {
		t.Fatal(err)
	}
	if err := laptop.svc.syncOnce(ctx, true); err != nil {
		t.Fatal(err)
	}
	desktop.sync()
	if ws, _ := desktop.svc.Workspaces(); ws[0].Tabs[0].Query != "SELECT 1" {
		t.Fatal("tabs uploaded again within the interval")
	}
	later := time.Now().Add(workspaceInterval + time.Minute)
	laptop.svc.now = func() time.Time { return later }
	if err := laptop.svc.syncOnce(ctx, true); err != nil {
		t.Fatal(err)
	}
	desktop.sync()
	if ws, _ := desktop.svc.Workspaces(); ws[0].Tabs[0].Query != "SELECT 3" {
		t.Fatalf("tabs not uploaded after the interval: %+v", ws)
	}
}

func TestHistoryAndRestore(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	sum, _ := laptop.conns.Save(pgConn("crm"))
	laptop.sync()
	c := laptop.conn(sum.ID)
	c.Host, c.Password = "broken.internal", "wrong"
	if _, err := laptop.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	desktop.sync()

	// The desktop uses its own key file path.
	c = desktop.conn(sum.ID)
	c.SSH.PrivateKey = "/home/dev/.ssh/id"
	if _, err := desktop.conns.Save(c); err != nil {
		t.Fatal(err)
	}
	desktop.sync()

	h, err := desktop.svc.History(ctx, localstore.KindConnection, sum.ID)
	if err != nil || len(h) != 3 {
		t.Fatalf("history: %d %v", len(h), err)
	}
	first := h[len(h)-1]
	if first.Device != laptop.svc.Status().Device.Name || !strings.Contains(string(first.Data), "db.internal") || h[0].Rev <= first.Rev {
		t.Fatalf("history entries: %+v", h)
	}
	if err := desktop.svc.RestoreVersion(ctx, localstore.KindConnection, sum.ID, first.Rev); err != nil {
		t.Fatal(err)
	}
	if c := desktop.conn(sum.ID); c.Host != "db.internal" || c.Password != "s3cret-crm" || c.SSH.PrivateKey != "/home/dev/.ssh/id" {
		t.Fatalf("restored on desktop: %+v", c)
	}
	desktop.sync()
	laptop.sync()
	if c := laptop.conn(sum.ID); c.Host != "db.internal" || c.Password != "s3cret-crm" || c.SSH.PrivateKey != "/Users/ann/.ssh/id_ed25519" {
		t.Fatalf("restore did not reach the laptop: %+v", c)
	}
	if h2, _ := laptop.svc.History(ctx, localstore.KindConnection, sum.ID); len(h2) != 4 {
		t.Fatalf("restoring did not add a version: %d", len(h2))
	}

	// Point in time: undo a delete and an edit; keep what was created since.
	q, _ := laptop.queries.Save(localstore.SavedQuery{Name: "Revenue", Query: "SELECT sum(total) FROM orders"})
	laptop.sync()
	time.Sleep(1100 * time.Millisecond) // the server's clock moves past the writes
	at := time.Now()
	time.Sleep(1100 * time.Millisecond)
	if err := laptop.conns.Delete(sum.ID); err != nil {
		t.Fatal(err)
	}
	q.Query = "DROP TABLE orders"
	if _, err := laptop.queries.Save(q); err != nil {
		t.Fatal(err)
	}
	newer, _ := laptop.queries.Save(localstore.SavedQuery{Name: "New", Query: "SELECT 1"})
	laptop.sync()
	n, err := laptop.svc.RestoreSnapshot(ctx, at)
	if err != nil || n != 2 {
		t.Fatalf("restored %d: %v", n, err)
	}
	if c := laptop.conn(sum.ID); c == nil || c.Password != "s3cret-crm" {
		t.Fatalf("deleted connection not restored: %+v", c)
	}
	qs, _ := laptop.queries.List()
	texts := map[string]string{}
	for _, q := range qs {
		texts[q.ID] = q.Query
	}
	if texts[q.ID] != "SELECT sum(total) FROM orders" || texts[newer.ID] != "SELECT 1" {
		t.Fatalf("queries after restore: %v", texts)
	}
	laptop.sync()
	desktop.sync()
	if desktop.conn(sum.ID) == nil {
		t.Fatal("restored connection did not sync")
	}
	if _, err := laptop.svc.RestoreSnapshot(ctx, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("restore from the future accepted")
	}
}

func TestConflictsList(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	q, _ := laptop.queries.Save(localstore.SavedQuery{Name: "Churn", Query: "SELECT 1"})
	laptop.sync()
	desktop.sync()
	q.Query = "SELECT 2"
	_, _ = laptop.queries.Save(q)
	q.Query = "SELECT 3"
	_, _ = desktop.queries.Save(q)
	laptop.sync()
	desktop.sync()

	list, err := desktop.svc.Conflicts(ctx)
	if err != nil || len(list) != 1 || list[0].OriginalID != q.ID || !strings.HasSuffix(list[0].Name, "(conflict copy)") {
		t.Fatalf("conflicts: %+v %v", list, err)
	}
	if desktop.svc.Status().Sync.Conflicts != 1 {
		t.Fatal("status doesn't count the conflict")
	}
	if l, _ := laptop.svc.Conflicts(ctx); len(l) != 0 {
		t.Fatal("conflict listed on the device that didn't make the copy")
	}
	if err := desktop.svc.DismissConflict(ctx, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := desktop.svc.Conflicts(ctx); len(l) != 0 || desktop.svc.Status().Sync.Conflicts != 0 {
		t.Fatal("dismissed conflict still listed")
	}
	if qs, _ := desktop.queries.List(); len(qs) != 2 {
		t.Fatal("dismissing deleted the copy")
	}

	// A copy the user deleted drops off the list.
	q.Query = "SELECT 4"
	_, _ = laptop.queries.Save(q)
	q.Query = "SELECT 5"
	_, _ = desktop.queries.Save(q)
	laptop.sync()
	desktop.sync()
	list, _ = desktop.svc.Conflicts(ctx)
	if len(list) != 1 {
		t.Fatalf("second conflict: %+v", list)
	}
	if err := desktop.queries.Delete(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := desktop.svc.Conflicts(ctx); len(l) != 0 {
		t.Fatal("deleted conflict copy still listed")
	}
}

func TestDeleteAndExportAccount(t *testing.T) {
	srv, laptop, desktop := twoDevices(t)
	ctx := context.Background()
	sum, _ := laptop.conns.Save(pgConn("ledger"))
	laptop.sync()
	email := laptop.svc.Status().User.Email

	// Someone else's account must not be touched.
	bob := newDevice(t, srv)
	bob.signIn("bob")
	rk, err := bob.svc.SetupEncryption(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := bob.svc.ConfirmRecoveryKey(ctx, rk); err != nil {
		t.Fatal(err)
	}
	_, _ = bob.conns.Save(pgConn("bobs"))
	bob.sync()

	// A device that is only signed in (e.g. a stolen Google account) can
	// neither export nor delete.
	stranger := newDevice(t, srv)
	stranger.signIn("ann")
	if _, err := stranger.svc.ExportAccount(ctx); err == nil {
		t.Fatal("pending device exported the account")
	}
	if err := stranger.svc.DeleteAccount(ctx, email); err == nil {
		t.Fatal("pending device deleted the account")
	}

	raw, err := laptop.svc.ExportAccount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var exp protocol.AccountExport
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatal(err)
	}
	if exp.User.Email != email || len(exp.Devices) != 3 || len(exp.Vaults) != 1 || len(exp.Vaults[0].Items) == 0 || len(exp.Events) == 0 {
		t.Fatalf("export: user %+v, %d devices, %d vaults, %d events", exp.User, len(exp.Devices), len(exp.Vaults), len(exp.Events))
	}
	if bytes.Contains(raw, []byte("s3cret-ledger")) || bytes.Contains(raw, []byte("bobs")) {
		t.Fatal("export holds plaintext or another account's data")
	}

	if err := laptop.svc.DeleteAccount(ctx, "someone@else.example"); err == nil || !laptop.svc.Status().SignedIn {
		t.Fatalf("wrong confirmation: %v", err)
	}
	if err := laptop.svc.DeleteAccount(ctx, " "+strings.ToUpper(email)+" "); err != nil {
		t.Fatal(err)
	}
	if laptop.svc.Status().SignedIn {
		t.Fatal("still signed in after deleting the account")
	}
	if laptop.conn(sum.ID) == nil {
		t.Fatal("local data removed with the cloud account")
	}
	_ = desktop.svc.SyncNow(ctx)
	_, _ = desktop.svc.Refresh(ctx)
	if desktop.svc.Status().SignedIn {
		t.Fatal("other device still signed in to a deleted account")
	}
	bob.sync()
	if raw, err := bob.svc.ExportAccount(ctx); err != nil || !bytes.Contains(raw, []byte(`"items"`)) {
		t.Fatalf("other account damaged: %v", err)
	}

	// Signing in again starts a new, empty account; local data uploads to it.
	laptop.signIn("ann")
	if st := laptop.svc.Status(); st.SetupDone || st.Device.Status != protocol.DeviceActive {
		t.Fatalf("new account: %+v", st)
	}
	rk, err = laptop.svc.SetupEncryption(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := laptop.svc.ConfirmRecoveryKey(ctx, rk); err != nil {
		t.Fatal(err)
	}
	laptop.sync()
	raw, _ = laptop.svc.ExportAccount(ctx)
	_ = json.Unmarshal(raw, &exp)
	if len(exp.Vaults) != 1 || len(exp.Vaults[0].Items) == 0 {
		t.Fatalf("local data not uploaded to the new account: %+v", exp.Vaults)
	}
}

// flakySource fails to apply changes while failing is set, like a local
// database that is full or locked.
type flakySource struct {
	Source
	failing bool
}

func (f *flakySource) SyncApply(rec localstore.SyncRecord, expect int64, dirty bool) (bool, int64, error) {
	if f.failing {
		return false, 0, errors.New("disk I/O error")
	}
	return f.Source.SyncApply(rec, expect, dirty)
}

// A change that could not be applied because of a local error is fetched
// again on the next run, not skipped for good.
func TestPullRetriesAfterLocalError(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	q, err := laptop.queries.Save(localstore.SavedQuery{Name: "Daily", Query: "SELECT 1"})
	if err != nil {
		t.Fatal(err)
	}
	laptop.sync()

	flaky := &flakySource{Source: desktop.svc.sync.Sources[localstore.KindSavedQuery], failing: true}
	desktop.svc.sync.Sources[localstore.KindSavedQuery] = flaky
	if err := desktop.svc.SyncNow(context.Background()); err == nil {
		t.Fatal("sync reported success though the change could not be applied")
	}
	if desktop.query(q.ID) != nil {
		t.Fatal("query applied while the source was failing")
	}

	flaky.failing = false
	desktop.sync()
	if got := desktop.query(q.ID); got == nil || got.Query != "SELECT 1" {
		t.Fatalf("query not fetched again after the error cleared: %+v", got)
	}
}

// Items written by a newer VetroLog are skipped, and arrive once this device
// is updated: the update downloads everything again.
func TestSkippedNewerItemsArriveAfterUpdate(t *testing.T) {
	_, laptop, desktop := twoDevices(t)
	ctx := context.Background()

	// The laptop runs a newer VetroLog: it writes a saved query in format v+1.
	vault, err := laptop.svc.syncVault(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vk, ok := laptop.svc.VaultKey(vault.ID, uint32(vault.CurrentKeyVersion))
	if !ok {
		t.Fatal("no vault key")
	}
	id := "0193c5a0-0000-7000-8000-00000000abcd"
	data, _ := json.Marshal(localstore.SavedQuery{ID: id, Name: "From the future", Query: "SELECT 2", CreatedAt: 1, UpdatedAt: 1})
	itemID := itemIDFor(localstore.KindSavedQuery, id)
	plain, _ := json.Marshal(payload{V: payloadVersion + 1, Kind: localstore.KindSavedQuery, LocalID: id,
		HLC: crypto.HLC{Wall: time.Now().UnixMilli(), Node: "laptop"}, Data: data})
	ct, err := crypto.SealItem(vk, crypto.ItemRef{VaultID: vault.ID, ItemID: itemID, ItemType: protocol.TypeSavedQuery}, plain)
	if err != nil {
		t.Fatal(err)
	}
	laptop.svc.op.Lock()
	err = laptop.svc.call(ctx, func(access string) error {
		_, err := laptop.svc.api.Batch(ctx, access, vault.ID, "future-item-1", protocol.BatchRequest{Writes: []protocol.Write{
			{ID: itemID, Type: protocol.TypeSavedQuery, KeyVersion: int(vk.Version), Ciphertext: ct}}})
		return err
	})
	laptop.svc.op.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// This version can't read it: skipped, and syncing again doesn't loop.
	desktop.sync()
	desktop.sync()
	if desktop.query(id) != nil {
		t.Fatal("item in a newer format was applied")
	}
	if v, _, _ := desktop.db.GetKV(ctx, kvSkippedNewer); v != strconv.Itoa(payloadVersion) {
		t.Fatalf("skip not recorded: %q", v)
	}

	// After updating, the item arrives.
	old := payloadVersion
	payloadVersion++
	t.Cleanup(func() { payloadVersion = old })
	desktop.sync()
	if got := desktop.query(id); got == nil || got.Query != "SELECT 2" {
		t.Fatalf("skipped item not fetched after updating: %+v", got)
	}
	if v, _, _ := desktop.db.GetKV(ctx, kvSkippedNewer); v != "" {
		t.Fatalf("skip marker left behind: %q", v)
	}
}
