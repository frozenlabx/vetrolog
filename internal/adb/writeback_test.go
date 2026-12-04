//go:build !windows

package adb

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testPkg    = "com.example.app"
	testDevice = "emulator-5554"
	testRemote = "databases/app.db"
)

// newWriteTestService returns a Service wired to the fake device from
// fakeDevice, plus helpers' paths. The fake `ps` lists the processes named
// in $FAKE_PROCS, so tests can mark the app as running.
func newWriteTestService(t *testing.T) (svc *Service, sandbox string, procsFile string) {
	t.Helper()
	c, sandbox, _ := fakeDevice(t)
	bin := filepath.Dir(c.adbPath)
	procsFile = filepath.Join(t.TempDir(), "procs")
	writeExec(t, filepath.Join(bin, "ps"), "#!/bin/sh\necho NAME\ncat \"$FAKE_PROCS\" 2>/dev/null\n")
	t.Setenv("FAKE_PROCS", procsFile)

	svc = &Service{
		client:   c,
		cacheDir: t.TempDir(),
		dbCaches: make(map[string]*dbCacheEntry),
		sqlPool:  make(map[string]*sql.DB),
	}
	t.Cleanup(func() {
		for p := range svc.sqlPool {
			svc.closePoolDB(p)
		}
	})
	return svc, sandbox, procsFile
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1) // keep per-connection pragmas on one connection
	return db
}

func mustExec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// installWalDB puts a WAL-mode database on the fake device whose newest rows
// (ids 4 and 5) exist only in its -wal file, as with an app that has not
// checkpointed yet. It also leaves a -shm file, as a device would.
func installWalDB(t *testing.T, sandbox string) {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "app.db")
	db := openTestDB(t, scratch)
	mustExec(t, db,
		"PRAGMA journal_mode = WAL",
		"CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO items (name) VALUES ('one'), ('two'), ('three')",
		"PRAGMA wal_checkpoint(TRUNCATE)",
		"PRAGMA wal_autocheckpoint = 0",
		"INSERT INTO items (name) VALUES ('four'), ('five')",
	)
	// Copy while the connection is open: closing would checkpoint the WAL away.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(scratch + suffix)
		if err != nil {
			t.Fatalf("reading scratch%s: %v", suffix, err)
		}
		if err := os.WriteFile(filepath.Join(sandbox, testRemote+suffix), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if info, _ := os.Stat(filepath.Join(sandbox, testRemote+"-wal")); info == nil || info.Size() == 0 {
		t.Fatal("test setup: device -wal is empty")
	}
	_ = db.Close()
}

// installRollbackDB puts a rollback-journal (DELETE mode) database on the device.
func installRollbackDB(t *testing.T, sandbox string) {
	t.Helper()
	db := openTestDB(t, filepath.Join(sandbox, testRemote))
	mustExec(t, db,
		"PRAGMA journal_mode = DELETE",
		"CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT)",
		"INSERT INTO items (name) VALUES ('one'), ('two'), ('three')",
	)
	_ = db.Close()
}

// headerJournalMode returns the file-format bytes 18/19 of a SQLite header:
// 1 = rollback journal, 2 = WAL.
func headerJournalMode(t *testing.T, path string) (byte, byte) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 20 {
		t.Fatalf("reading header of %s: %v", path, err)
	}
	return data[18], data[19]
}

func assertNoSideFiles(t *testing.T, sandbox string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm", "-journal", ".vetrolog-tmp"} {
		if _, err := os.Stat(filepath.Join(sandbox, testRemote+suffix)); err == nil {
			t.Errorf("device still has %s%s after write-back", testRemote, suffix)
		}
	}
}

// deviceRows opens the device database the way the app would on next launch.
func deviceRows(t *testing.T, sandbox string) map[int]string {
	t.Helper()
	db := openTestDB(t, filepath.Join(sandbox, testRemote))
	defer db.Close()

	var check string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("device database integrity_check = %q, %v", check, err)
	}
	rows, err := db.Query("SELECT id, name FROM items ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[int]string{}
	for rows.Next() {
		var id int
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatal(err)
		}
		got[id] = name
	}
	return got
}

func TestWriteBackKeepsUncheckpointedWalData(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installWalDB(t, sandbox)

	err := svc.UpdateRow(testDevice, testPkg, testRemote, "items",
		map[string]interface{}{"id": 2}, map[string]interface{}{"name": "TWO"})
	if err != nil {
		t.Fatalf("UpdateRow: %v", err)
	}

	assertNoSideFiles(t, sandbox)
	if w, r := headerJournalMode(t, filepath.Join(sandbox, testRemote)); w != 2 || r != 2 {
		t.Errorf("WAL database header = %d/%d, want 2/2 (mode preserved)", w, r)
	}
	want := map[int]string{1: "one", 2: "TWO", 3: "three", 4: "four", 5: "five"}
	if got := deviceRows(t, sandbox); !mapsEqual(got, want) {
		t.Fatalf("device rows = %v, want %v (rows 4-5 lived only in the -wal)", got, want)
	}
}

func TestWriteBackPreservesRollbackJournalMode(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installRollbackDB(t, sandbox)
	// A stale hot journal on the device would roll back the new file on the
	// app's next open; it must be removed by the write-back.
	if err := os.WriteFile(filepath.Join(sandbox, testRemote+"-journal"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := svc.DeleteRow(testDevice, testPkg, testRemote, "items", map[string]interface{}{"id": 1}); err != nil {
		t.Fatalf("DeleteRow: %v", err)
	}

	assertNoSideFiles(t, sandbox)
	if w, r := headerJournalMode(t, filepath.Join(sandbox, testRemote)); w != 1 || r != 1 {
		t.Errorf("rollback database header = %d/%d, want 1/1 (not converted to WAL)", w, r)
	}
	want := map[int]string{2: "two", 3: "three"}
	if got := deviceRows(t, sandbox); !mapsEqual(got, want) {
		t.Fatalf("device rows = %v, want %v", got, want)
	}
}

func TestWriteRefusedWhileAppRunning(t *testing.T) {
	for _, proc := range []string{testPkg, testPkg + ":sync_service"} {
		t.Run(proc, func(t *testing.T) {
			svc, sandbox, procs := newWriteTestService(t)
			installWalDB(t, sandbox)
			if err := os.WriteFile(procs, []byte("system_server\n"+proc+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			before := snapshotDevice(t, sandbox)

			err := svc.UpdateRow(testDevice, testPkg, testRemote, "items",
				map[string]interface{}{"id": 1}, map[string]interface{}{"name": "x"})
			var running ErrAppRunning
			if !errors.As(err, &running) {
				t.Fatalf("UpdateRow while running: err = %v, want ErrAppRunning", err)
			}

			res, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "DELETE FROM items")
			if err != nil || res.Success || !strings.Contains(res.Error, "is running") {
				t.Fatalf("ExecuteQuery while running = %+v, %v; want failure mentioning the app is running", res, err)
			}

			if after := snapshotDevice(t, sandbox); !mapsEqualBytes(before, after) {
				t.Fatal("device files changed although the write was refused")
			}
		})
	}
}

func TestFailedPushDiscardsLocalCopyAndLeavesDevice(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installRollbackDB(t, sandbox)
	before := snapshotDevice(t, sandbox)

	// Prime the cache, then make the sandbox directory read-only so the push fails.
	if _, err := svc.ensureDatabaseSynced(testDevice, testPkg, testRemote, true); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Join(sandbox, "databases")
	if err := os.Chmod(dbDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbDir, 0o755) })

	res, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "UPDATE items SET name = 'x'")
	if err != nil || res.Success || !strings.Contains(res.Error, "not saved to the device") {
		t.Fatalf("ExecuteQuery with failing push = %+v, %v; want a not-saved failure", res, err)
	}

	_ = os.Chmod(dbDir, 0o755)
	if after := snapshotDevice(t, sandbox); !mapsEqualBytes(before, after) {
		t.Fatal("device database changed although the push failed")
	}
	localPath := svc.getLocalCachePath(testDevice, testPkg, filepath.Base(testRemote))
	if _, err := os.Stat(localPath); err == nil {
		t.Fatal("local copy with the unsaved change was kept; it must be discarded")
	}

	// The next read re-pulls the device's real (unchanged) data.
	got, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "SELECT name FROM items WHERE id = 1")
	if err != nil || !got.Success || len(got.Rows) != 1 || got.Rows[0]["name"] != "one" {
		t.Fatalf("read after failed write = %+v, %v; want the device's original value", got, err)
	}
}

func TestFailedStatementDoesNotPush(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installRollbackDB(t, sandbox)
	before := snapshotDevice(t, sandbox)

	res, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "UPDATE no_such_table SET x = 1")
	if err != nil || res.Success {
		t.Fatalf("ExecuteQuery(bad SQL) = %+v, %v; want failure", res, err)
	}
	if after := snapshotDevice(t, sandbox); !mapsEqualBytes(before, after) {
		t.Fatal("device changed after a failed statement")
	}
	localPath := svc.getLocalCachePath(testDevice, testPkg, filepath.Base(testRemote))
	if _, err := os.Stat(localPath); err != nil {
		t.Fatal("local copy was discarded although nothing changed")
	}
}

func TestPartiallyAppliedScriptDiscardsLocalCopy(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installRollbackDB(t, sandbox)
	before := snapshotDevice(t, sandbox)

	res, err := svc.ExecuteQuery(testDevice, testPkg, testRemote,
		"UPDATE items SET name = 'changed' WHERE id = 1; INSERT INTO no_such_table VALUES (1)")
	if err != nil || res.Success {
		t.Fatalf("ExecuteQuery(partial script) = %+v, %v; want failure", res, err)
	}
	if after := snapshotDevice(t, sandbox); !mapsEqualBytes(before, after) {
		t.Fatal("device changed after a failed script")
	}

	got, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "SELECT name FROM items WHERE id = 1")
	if err != nil || !got.Success || len(got.Rows) != 1 || got.Rows[0]["name"] != "one" {
		t.Fatalf("read after partial script = %+v, %v; want the unchanged device value", got, err)
	}
}

func TestMissingWalPullIsAnError(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installWalDB(t, sandbox)
	walPath := filepath.Join(sandbox, testRemote+"-wal")
	if err := os.Chmod(walPath, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(walPath, 0o644) })

	if _, err := svc.ensureDatabaseSynced(testDevice, testPkg, testRemote, true); err == nil {
		t.Fatal("sync succeeded although the -wal could not be pulled (newest rows would be lost)")
	}
}

func TestSuccessfulWriteThenReadDoesNotRepull(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installWalDB(t, sandbox)

	res, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "INSERT INTO items (name) VALUES ('six')")
	if err != nil || !res.Success || res.Affected != 1 {
		t.Fatalf("ExecuteQuery(insert) = %+v, %v", res, err)
	}
	got, err := svc.ExecuteQuery(testDevice, testPkg, testRemote, "SELECT COUNT(*) AS n FROM items")
	if err != nil || !got.Success || len(got.Rows) != 1 {
		t.Fatalf("count after insert = %+v, %v", got, err)
	}
	if n, _ := got.Rows[0]["n"].(int64); n != 6 {
		t.Fatalf("count after insert = %v, want 6", got.Rows[0]["n"])
	}
	if rows := deviceRows(t, sandbox); rows[6] != "six" {
		t.Fatalf("device rows = %v, want row 6 = six", rows)
	}
}

func snapshotDevice(t *testing.T, sandbox string) map[string][]byte {
	t.Helper()
	snap := map[string][]byte{}
	entries, err := os.ReadDir(filepath.Join(sandbox, "databases"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(sandbox, "databases", e.Name()))
		if err == nil {
			snap[e.Name()] = data
		}
	}
	return snap
}

func mapsEqual(a, b map[int]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func mapsEqualBytes(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !bytes.Equal(b[k], v) {
			return false
		}
	}
	return true
}

func TestRowEditMustMatchExactlyOneRow(t *testing.T) {
	svc, sandbox, _ := newWriteTestService(t)
	installRollbackDB(t, sandbox)
	db := openTestDB(t, filepath.Join(sandbox, testRemote))
	mustExec(t, db, "INSERT INTO items (name) VALUES ('two')") // ids 2 and 4 share a name
	_ = db.Close()
	before := snapshotDevice(t, sandbox)

	cases := []struct {
		name    string
		run     func() error
		wantErr string
	}{
		{"update non-unique key", func() error {
			return svc.UpdateRow(testDevice, testPkg, testRemote, "items",
				map[string]interface{}{"name": "two"}, map[string]interface{}{"name": "X"})
		}, "matched 2 rows"},
		{"delete non-unique key", func() error {
			return svc.DeleteRow(testDevice, testPkg, testRemote, "items", map[string]interface{}{"name": "two"})
		}, "matched 2 rows"},
		{"update missing row", func() error {
			return svc.UpdateRow(testDevice, testPkg, testRemote, "items",
				map[string]interface{}{"id": 99}, map[string]interface{}{"name": "X"})
		}, "no row matched"},
		{"update without key", func() error {
			return svc.UpdateRow(testDevice, testPkg, testRemote, "items",
				map[string]interface{}{}, map[string]interface{}{"name": "X"})
		}, "no primary key"},
		{"delete without key", func() error {
			return svc.DeleteRow(testDevice, testPkg, testRemote, "items", map[string]interface{}{})
		}, "no primary key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
			}
			if after := snapshotDevice(t, sandbox); !mapsEqualBytes(before, after) {
				t.Fatal("device changed after a refused row edit")
			}
		})
	}

	// A key that names one row still works after the refusals.
	if err := svc.UpdateRow(testDevice, testPkg, testRemote, "items",
		map[string]interface{}{"id": 4}, map[string]interface{}{"name": "four"}); err != nil {
		t.Fatalf("UpdateRow by primary key: %v", err)
	}
	want := map[int]string{1: "one", 2: "two", 3: "three", 4: "four"}
	if got := deviceRows(t, sandbox); !mapsEqual(got, want) {
		t.Fatalf("device rows = %v, want %v", got, want)
	}
}
