package localstore

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWorkspaceSync(t *testing.T) {
	d, _ := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	key := bytes.Repeat([]byte{7}, 32)
	prefs, err := NewPrefsRepo(d, key)
	if err != nil {
		t.Fatal(err)
	}
	device := "dev-a"
	ws, err := NewWorkspaceRepo(d, key, prefs, func() string { return device })
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	d.SetOnWrite(func() { writes.Add(1) })

	tabs := `{"at":3,"value":{"tabs":[{"id":"1","title":"A","query":"SELECT 1"},{"id":"2","title":"Big","query":"` +
		strings.Repeat("y", maxTabQueryBytes+1) + `"},{"id":"3","title":"C","query":"SELECT 3"}],"activeTabId":"3"}}`
	if err := prefs.Set(PrefWorkspaceDesktop, json.RawMessage(tabs)); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 0 {
		t.Fatal("a tab change scheduled a sync right away")
	}
	recs, err := ws.SyncRecords(true)
	if err != nil || len(recs) != 1 || recs[0].ID != "dev-a/desktop" {
		t.Fatalf("records: %+v %v", recs, err)
	}
	var w Workspace
	_ = json.Unmarshal(recs[0].Data, &w)
	if len(w.Tabs) != 2 || w.Omitted != 1 || w.Active != 1 || w.SavedAt != 3 {
		t.Fatalf("workspace: %+v", w)
	}
	if err := ws.SyncMarkClean(recs[0].ID, recs[0].UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if r, _ := ws.SyncRecords(true); len(r) != 0 {
		t.Fatal("still dirty after upload")
	}

	// Another device's tabs are stored (compare-and-set), never applied.
	other := SyncRecord{Kind: KindWorkspace, ID: "dev-b/web", Data: json.RawMessage(`{"surface":"web","tabs":[{"title":"B","query":"SELECT 2"}],"savedAt":9}`)}
	ok, stamp, err := ws.SyncApply(other, 0, false)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, _, _ := ws.SyncApply(other, 0, false); ok {
		t.Fatal("stale write accepted")
	}
	if got, _ := ws.SyncGet("dev-b/web"); got == nil || got.UpdatedAt != stamp {
		t.Fatalf("get: %+v", got)
	}
	// A copy of this device's own workspace changes nothing here.
	if ok, _, err := ws.SyncApply(SyncRecord{Kind: KindWorkspace, ID: "dev-a/desktop", Data: json.RawMessage(`{"tabs":[]}`)}, 0, false); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if v, _ := prefs.Get(PrefWorkspaceDesktop); string(v) != tabs {
		t.Fatal("own tabs replaced")
	}
	list, err := ws.Remote()
	if err != nil || len(list) != 1 || list[0].DeviceID != "dev-b" || list[0].Tabs[0].Query != "SELECT 2" {
		t.Fatalf("remote: %+v %v", list, err)
	}
	if ok, _, _ := ws.SyncApply(SyncRecord{Kind: KindWorkspace, ID: "dev-b/web", Deleted: true}, stamp, false); !ok {
		t.Fatal("delete refused")
	}
	if list, _ := ws.Remote(); len(list) != 0 {
		t.Fatal("deleted workspace still listed")
	}

	// Signed out: nothing to publish.
	device = ""
	if r, _ := ws.SyncRecords(false); len(r) != 0 {
		t.Fatal("published while signed out")
	}
}
