package localstore

import (
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"vetrolog/internal/db/types"
)

func TestConnectionSyncApplyIsCompareAndSet(t *testing.T) {
	d, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	var writes atomic.Int32
	d.SetOnWrite(func() { writes.Add(1) })

	sum, err := r.Save(conn("prod"))
	if err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 1 {
		t.Fatalf("user write hook ran %d times", writes.Load())
	}
	dirty, err := r.SyncRecords(true)
	if err != nil || len(dirty) != 1 || dirty[0].ID != sum.ID || dirty[0].Deleted {
		t.Fatalf("dirty: %+v %v", dirty, err)
	}
	var full types.ConnectionConfig
	_ = json.Unmarshal(dirty[0].Data, &full)
	if full.Password != "pw-prod" || full.SSH == nil || full.SSH.PrivateKey != testPEM {
		t.Fatalf("sync record lacks secrets: %+v", full)
	}

	// Uploaded: clean. A later edit stays dirty even if the old upload is
	// acknowledged afterwards.
	if err := r.SyncMarkClean(sum.ID, dirty[0].UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.SyncRecords(true); len(d) != 0 {
		t.Fatalf("still dirty after upload: %+v", d)
	}
	time.Sleep(2 * time.Millisecond)
	edited := conn("prod")
	edited.ID, edited.Host = sum.ID, "db2.internal"
	if _, err := r.Save(edited); err != nil {
		t.Fatal(err)
	}
	if err := r.SyncMarkClean(sum.ID, dirty[0].UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.SyncRecords(true); len(d) != 1 {
		t.Fatal("a newer local edit was marked clean")
	}

	// Remote apply only if the row is unchanged since it was read.
	cur, _ := r.SyncGet(sum.ID)
	remote := full
	remote.Host = "remote.example"
	data, _ := json.Marshal(remote)
	if ok, _, err := r.SyncApply(SyncRecord{Kind: KindConnection, ID: sum.ID, Data: data}, cur.UpdatedAt-1, false); err != nil || ok {
		t.Fatalf("stale apply wrote: %v %v", ok, err)
	}
	ok, stamp, err := r.SyncApply(SyncRecord{Kind: KindConnection, ID: sum.ID, Data: data}, cur.UpdatedAt, false)
	if err != nil || !ok || stamp <= cur.UpdatedAt {
		t.Fatalf("apply: %v %d %v", ok, stamp, err)
	}
	got, _ := r.Get(sum.ID)
	if got.Host != "remote.example" || got.Password != "pw-prod" {
		t.Fatalf("after apply: %+v", got)
	}
	if d, _ := r.SyncRecords(true); len(d) != 0 {
		t.Fatal("a synced write is dirty")
	}
	if writes.Load() != 2 {
		t.Fatalf("sync writes ran the user write hook (%d)", writes.Load())
	}

	// A new record from another device (expect 0 = no row), then its delete.
	newID := "0190c1a0-0000-7000-8000-000000000001"
	other := conn("staging")
	other.ID = newID
	data, _ = json.Marshal(other)
	ok, stamp, err = r.SyncApply(SyncRecord{Kind: KindConnection, ID: newID, Data: data}, 0, false)
	if err != nil || !ok {
		t.Fatalf("insert: %v %v", ok, err)
	}
	if ok, _, _ := r.SyncApply(SyncRecord{Kind: KindConnection, ID: newID, Deleted: true}, stamp, false); !ok {
		t.Fatal("remote delete not applied")
	}
	if c, _ := r.Get(newID); c != nil {
		t.Fatal("deleted connection still listed")
	}
	if rec, _ := r.SyncGet(newID); rec == nil || !rec.Deleted {
		t.Fatalf("tombstone: %+v", rec)
	}
}

func TestSQLiteConnectionsStayLocal(t *testing.T) {
	_, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	if _, err := r.Save(&types.ConnectionConfig{Name: "local", Engine: types.EngineSQLite, FilePath: "/tmp/app.db"}); err != nil {
		t.Fatal(err)
	}
	if recs, _ := r.SyncRecords(false); len(recs) != 0 {
		t.Fatalf("sqlite connection would sync: %+v", recs)
	}
}

func TestSavedQueryAndPrefSync(t *testing.T) {
	d, _ := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	q := NewSavedQueryRepo(d)
	saved, err := q.Save(SavedQuery{Name: "Top", Query: "select 1"})
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := q.SyncRecords(true)
	if len(recs) != 1 || recs[0].ID != saved.ID {
		t.Fatalf("dirty queries: %+v", recs)
	}
	bad, _ := json.Marshal(SavedQuery{Name: "", Query: "x"})
	if _, _, err := q.SyncApply(SyncRecord{Kind: KindSavedQuery, ID: saved.ID, Data: bad}, saved.UpdatedAt, false); err == nil {
		t.Fatal("invalid saved query from sync accepted")
	}

	p, err := NewPrefsRepo(d, testKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Set(PrefSettingsAI, json.RawMessage(`{"key":"sk-secret"}`)); err != nil {
		t.Fatal(err)
	}
	if err := p.Set(PrefAppearance, json.RawMessage(`{"theme":"dark"}`)); err != nil {
		t.Fatal(err)
	}
	prefs, _ := p.SyncRecords(true)
	if len(prefs) != 1 || prefs[0].ID != PrefAppearance || string(prefs[0].Data) != `{"theme":"dark"}` {
		t.Fatalf("synced prefs (AI settings must stay local): %+v", prefs)
	}
	if _, _, err := p.SyncApply(SyncRecord{Kind: KindPref, ID: PrefSettingsAI, Data: []byte(`{}`)}, 0, false); err == nil {
		t.Fatal("sync wrote an unsynced preference")
	}
	if ok, _, err := p.SyncApply(SyncRecord{Kind: KindPref, ID: PrefAppearance, Data: []byte(`{"theme":"light"}`)}, prefs[0].UpdatedAt, false); !ok || err != nil {
		t.Fatalf("pref apply: %v %v", ok, err)
	}
	if v, _ := p.Get(PrefAppearance); string(v) != `{"theme":"light"}` {
		t.Fatalf("pref after apply: %s", v)
	}
}

func TestSyncStateEncryptsBaseAndResets(t *testing.T) {
	d, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	st, err := NewSyncState(d, testKey)
	if err != nil {
		t.Fatal(err)
	}
	base := json.RawMessage(`{"password":"hunter2"}`)
	it := SyncItem{ItemID: "i1", VaultID: "v1", Kind: KindConnection, LocalID: "c1", Rev: 7, HLC: `{"w":1}`, Base: base}
	if err := st.Put(it); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	_ = d.sql.QueryRow("SELECT base FROM sync_items WHERE item_id = 'i1'").Scan(&raw)
	if len(raw) == 0 || json.Valid(raw) {
		t.Fatal("merge base stored in plain text")
	}
	got, err := st.ByLocal("v1", KindConnection, "c1")
	if err != nil || got == nil || got.Rev != 7 || string(got.Base) != string(base) {
		t.Fatalf("by local: %+v %v", got, err)
	}
	if err := st.SetSeq("v1", 42); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Seq("v1"); n != 42 {
		t.Fatalf("seq %d", n)
	}
	sum, _ := r.Save(conn("a"))
	recs, _ := r.SyncRecords(true)
	_ = r.SyncMarkClean(sum.ID, recs[0].UpdatedAt)
	if err := st.Reset(); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Seq("v1"); n != 0 {
		t.Fatal("seq kept after reset")
	}
	if got, _ := st.Item("i1"); got != nil {
		t.Fatal("item kept after reset")
	}
	if recs, _ := r.SyncRecords(true); len(recs) != 1 {
		t.Fatal("local records not marked for upload after reset")
	}
}

func TestLease(t *testing.T) {
	d, _ := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	if ok, err := d.AcquireLease("sync", "app", time.Minute); !ok || err != nil {
		t.Fatalf("first: %v %v", ok, err)
	}
	if ok, _ := d.AcquireLease("sync", "daemon", time.Minute); ok {
		t.Fatal("second owner got a held lease")
	}
	if ok, _ := d.AcquireLease("sync", "app", time.Minute); !ok {
		t.Fatal("owner could not renew")
	}
	if err := d.ReleaseLease("sync", "app"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.AcquireLease("sync", "daemon", time.Millisecond); !ok {
		t.Fatal("released lease not available")
	}
	time.Sleep(5 * time.Millisecond)
	if ok, _ := d.AcquireLease("sync", "app", time.Minute); !ok {
		t.Fatal("expired lease not available")
	}
}
