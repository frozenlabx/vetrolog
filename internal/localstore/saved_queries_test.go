package localstore

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openQueries(t *testing.T) (*DB, *SavedQueryRepo) {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, NewSavedQueryRepo(d)
}

func TestSavedQueryCreateUpdateList(t *testing.T) {
	_, r := openQueries(t)
	q, err := r.Save(SavedQuery{Name: "  Active users ", Folder: "/reports/", Query: "SELECT * FROM users WHERE active"})
	if err != nil {
		t.Fatal(err)
	}
	if q.ID == "" || q.Name != "Active users" || q.Folder != "reports" || q.CreatedAt == 0 || q.UpdatedAt != q.CreatedAt {
		t.Fatalf("created %+v", q)
	}
	time.Sleep(2 * time.Millisecond)
	q.Query = "SELECT id FROM users WHERE active"
	up, err := r.Save(q)
	if err != nil {
		t.Fatal(err)
	}
	if up.ID != q.ID || up.CreatedAt != q.CreatedAt || up.UpdatedAt <= q.CreatedAt {
		t.Fatalf("updated %+v (was %+v)", up, q)
	}
	if _, err := r.Save(SavedQuery{Name: "b", Query: "SELECT 2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Save(SavedQuery{Name: "A", Query: "SELECT 1"}); err != nil {
		t.Fatal(err)
	}
	list, err := r.List()
	if err != nil || len(list) != 3 {
		t.Fatalf("%v %v", list, err)
	}
	// No folder first, names case-insensitively, then folders.
	if list[0].Name != "A" || list[1].Name != "b" || list[2].Name != "Active users" || list[2].Query != "SELECT id FROM users WHERE active" {
		t.Fatalf("order: %s, %s, %s", list[0].Name, list[1].Name, list[2].Name)
	}
}

func TestSavedQueryValidation(t *testing.T) {
	_, r := openQueries(t)
	cases := []SavedQuery{
		{Name: " ", Query: "SELECT 1"},
		{Name: "x", Query: "  \n"},
		{Name: strings.Repeat("n", maxQueryNameLen+1), Query: "SELECT 1"},
		{Name: "x", Folder: strings.Repeat("f", maxQueryFolderLen+1), Query: "SELECT 1"},
		{Name: "x", Query: strings.Repeat("a", maxQueryBytes+1)},
	}
	for i, c := range cases {
		_, err := r.Save(c)
		var invalid InvalidSavedQueryError
		if !errors.As(err, &invalid) {
			t.Errorf("case %d: err = %v, want a validation error", i, err)
		}
	}
	if list, _ := r.List(); len(list) != 0 {
		t.Fatalf("invalid queries were stored: %v", list)
	}
}

func TestSavedQueryDeleteKeepsTombstone(t *testing.T) {
	d, r := openQueries(t)
	q, _ := r.Save(SavedQuery{Name: "x", Description: "secret note", Query: "SELECT secret FROM t"})
	if err := r.Delete(q.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(q.ID); !errors.Is(err, ErrSavedQueryNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if list, _ := r.List(); len(list) != 0 {
		t.Fatal("deleted query listed")
	}
	var deleted *int64
	var query, desc string
	if err := d.sql.QueryRow("SELECT deleted_at, query, description FROM saved_queries WHERE id = ?", q.ID).Scan(&deleted, &query, &desc); err != nil {
		t.Fatal(err)
	}
	if deleted == nil || query != "" || desc != "" {
		t.Fatalf("tombstone keeps content: %v %q %q", deleted, query, desc)
	}
	// Saving it again (e.g. undo) brings it back with its original creation time.
	q.Query = "SELECT 1"
	back, err := r.Save(q)
	if err != nil || back.CreatedAt != q.CreatedAt {
		t.Fatalf("revive: %+v %v", back, err)
	}
	if list, _ := r.List(); len(list) != 1 {
		t.Fatal("revived query missing")
	}
}

func TestSchemaUpgradesFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Pretend this database was created by the previous version.
	if _, err := d.sql.Exec("DROP TABLE saved_queries; DROP TABLE prefs; DROP TABLE sync_items; DROP TABLE remote_workspaces; PRAGMA user_version = 1"); err != nil {
		t.Fatal(err)
	}
	r, _ := NewConnectionRepo(d, testKey)
	if _, err := r.Save(conn("kept")); err != nil {
		t.Fatal(err)
	}
	d.Close()

	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if _, err := NewSavedQueryRepo(d2).Save(SavedQuery{Name: "x", Query: "SELECT 1"}); err != nil {
		t.Fatalf("saved queries after upgrade: %v", err)
	}
	r2, _ := NewConnectionRepo(d2, testKey)
	if all, _ := r2.LoadAll(); len(all) != 1 || all[0].Password != "pw-kept" {
		t.Fatalf("connections after upgrade: %+v", all)
	}
}
