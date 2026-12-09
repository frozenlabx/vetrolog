package localstore

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"vetrolog/internal/db"
	"vetrolog/internal/db/types"
)

const testPEM = "-----BEGIN OPENSSH PRIVATE KEY-----\nAAAAsecretkeymaterial\n-----END OPENSSH PRIVATE KEY-----\n"

var testKey = bytes.Repeat([]byte{7}, 32)

func openRepo(t *testing.T, path string) (*DB, *ConnectionRepo) {
	t.Helper()
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	r, err := NewConnectionRepo(d, testKey)
	if err != nil {
		t.Fatal(err)
	}
	return d, r
}

func conn(name string) *types.ConnectionConfig {
	return &types.ConnectionConfig{
		Name: name, Engine: types.EnginePostgres, Host: "db.internal", Port: 5432, User: "app",
		Password: "pw-" + name, Environment: "staging", SafeMode: true,
		SSH: &types.SSHTunnelConfig{Enabled: true, Host: "bastion", Port: 22, User: "ops",
			AuthMethod: "private_key", PrivateKey: testPEM, Passphrase: "pp-" + name, Password: "sp-" + name},
	}
}

func TestRepoRoundTripAndMaskedSecretsKept(t *testing.T) {
	_, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	sum, err := r.Save(conn("a"))
	if err != nil {
		t.Fatal(err)
	}
	if sum.ID == "" || !sum.HasSSH || sum.Name != "a" {
		t.Fatalf("summary %+v", sum)
	}
	got, err := r.Get(sum.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != "pw-a" || got.SSH.Password != "sp-a" || got.SSH.Passphrase != "pp-a" || got.SSH.PrivateKey != testPEM ||
		got.Host != "db.internal" || !got.SafeMode || got.CreatedAt == 0 {
		t.Fatalf("round trip: %+v %+v", got, got.SSH)
	}

	// The UI sends masked or empty secrets back when they were not changed.
	edit := *got
	ssh := *got.SSH
	edit.SSH = &ssh
	edit.Name, edit.Password, edit.SSH.Password, edit.SSH.Passphrase, edit.SSH.PrivateKey = "a2", passwordMask, "", passwordMask, passwordMask
	if _, err := r.Save(&edit); err != nil {
		t.Fatal(err)
	}
	got2, _ := r.Get(sum.ID)
	if got2.Name != "a2" || got2.Password != "pw-a" || got2.SSH.Password != "sp-a" || got2.SSH.Passphrase != "pp-a" ||
		got2.SSH.PrivateKey != testPEM || got2.CreatedAt != got.CreatedAt {
		t.Fatalf("masked save lost data: %+v %+v", got2, got2.SSH)
	}

	// Switching to a key file path drops the stored pasted key.
	edit.SSH.PrivateKey = "/home/ops/.ssh/id_ed25519"
	if _, err := r.Save(&edit); err != nil {
		t.Fatal(err)
	}
	if got3, _ := r.Get(sum.ID); got3.SSH.PrivateKey != "/home/ops/.ssh/id_ed25519" {
		t.Fatalf("key path = %q", got3.SSH.PrivateKey)
	}

	// A new password replaces the old one.
	edit.Password = "new-pw"
	if _, err := r.Save(&edit); err != nil {
		t.Fatal(err)
	}
	if got4, _ := r.Get(sum.ID); got4.Password != "new-pw" {
		t.Fatalf("password = %q", got4.Password)
	}
}

func TestRepoKeepsSaveOrderAndListsSummaries(t *testing.T) {
	_, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	var ids []string
	for _, n := range []string{"c", "a", "b"} {
		s, err := r.Save(conn(n))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
	}
	// Updating the first one must not move it to the end.
	first, _ := r.Get(ids[0])
	first.Name = "c2"
	if _, err := r.Save(first); err != nil {
		t.Fatal(err)
	}
	sums, err := r.ListSummaries()
	if err != nil || len(sums) != 3 {
		t.Fatalf("%v %v", sums, err)
	}
	if sums[0].Name != "c2" || sums[1].Name != "a" || sums[2].Name != "b" {
		t.Fatalf("order: %v %v %v", sums[0].Name, sums[1].Name, sums[2].Name)
	}
}

func TestRepoDeleteLeavesTombstoneWithoutSecrets(t *testing.T) {
	d, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	s, _ := r.Save(conn("gone"))
	if err := r.Delete(s.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete("no-such-id"); err != nil {
		t.Fatalf("deleting an unknown id: %v", err)
	}
	if _, err := r.Get(s.ID); err == nil {
		t.Fatal("deleted connection still returned")
	}
	if all, _ := r.LoadAll(); len(all) != 0 {
		t.Fatalf("deleted connection listed: %v", all)
	}
	var deletedAt *int64
	var secrets []byte
	var dirty int
	if err := d.sql.QueryRow("SELECT deleted_at, secrets, sync_dirty FROM connections WHERE id = ?", s.ID).Scan(&deletedAt, &secrets, &dirty); err != nil {
		t.Fatal(err)
	}
	if deletedAt == nil || secrets != nil || dirty != 1 {
		t.Fatalf("tombstone: deleted_at=%v secrets=%v dirty=%d", deletedAt, secrets, dirty)
	}

	// Saving the same id again brings it back.
	c := conn("back")
	c.ID = s.ID
	if _, err := r.Save(c); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Get(s.ID); err != nil || got.Password != "pw-back" {
		t.Fatalf("revived: %+v %v", got, err)
	}
}

func TestRepoNeverStoresSecretsInPlainText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	_, r := openRepo(t, path)
	for i := 0; i < 5; i++ {
		if _, err := r.Save(conn(fmt.Sprintf("n%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + "-wal"} {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, secret := range []string{"pw-n1", "sp-n1", "pp-n1", "secretkeymaterial", "BEGIN OPENSSH"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("%s contains %q in plain text", filepath.Base(p), secret)
			}
		}
		if info, _ := os.Stat(p); info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", filepath.Base(p), info.Mode().Perm())
		}
	}
}

func TestRepoSecretsAreBoundToTheirRow(t *testing.T) {
	d, r := openRepo(t, filepath.Join(t.TempDir(), "v.db"))
	a, _ := r.Save(conn("a"))
	b, _ := r.Save(conn("b"))
	if _, err := d.sql.Exec("UPDATE connections SET secrets = (SELECT secrets FROM connections WHERE id = ?) WHERE id = ?", a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	got, err := r.Get(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != "" {
		t.Fatalf("secrets copied from another row decrypted to %q", got.Password)
	}
	// A wrong key never yields ciphertext as the password either.
	other, _ := NewConnectionRepo(d, bytes.Repeat([]byte{9}, 32))
	if got, _ := other.Get(a.ID); got.Password != "" {
		t.Fatalf("wrong key gave %q", got.Password)
	}
}

// The desktop app and the VS Code daemon open the same database.
func TestRepoTwoProcessesWriteConcurrently(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	_, r1 := openRepo(t, path)
	_, r2 := openRepo(t, path)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 50; i++ {
		for _, r := range []*ConnectionRepo{r1, r2} {
			wg.Add(1)
			go func(r *ConnectionRepo, i int) {
				defer wg.Done()
				if _, err := r.Save(conn(fmt.Sprintf("c%d", i))); err != nil {
					errs <- err
				}
			}(r, i)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	a1, _ := r1.LoadAll()
	a2, _ := r2.LoadAll()
	if len(a1) != 100 || len(a2) != 100 {
		t.Fatalf("saw %d and %d connections, want 100", len(a1), len(a2))
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	d, _ := openRepo(t, path)
	if _, err := d.sql.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(migrations)+1)); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := Open(path); err == nil {
		t.Fatal("opened a database from a newer version")
	}
}

func legacyStore(t *testing.T, dir string, names ...string) (*db.Store, []string) {
	t.Helper()
	s, err := db.NewStoreWithPath(filepath.Join(dir, "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, n := range names {
		sum, err := s.Save(conn(n))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sum.ID)
	}
	return s, ids
}

func TestImportLegacyOnceAndLeavesJSONUntouched(t *testing.T) {
	dir := t.TempDir()
	legacy, ids := legacyStore(t, dir, "one", "two")

	_, r := openRepo(t, filepath.Join(dir, "v.db"))
	n, err := r.ImportLegacy(legacy)
	if err != nil || n != 2 {
		t.Fatalf("import = %d, %v", n, err)
	}
	for i, id := range ids {
		got, err := r.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"one", "two"}[i]
		if got.Name != want || got.Password != "pw-"+want || got.SSH.PrivateKey != testPEM || got.SSH.Passphrase != "pp-"+want {
			t.Fatalf("imported %+v %+v", got, got.SSH)
		}
	}
	// Later changes to the JSON file are not imported again.
	if _, err := legacy.Save(conn("three")); err != nil {
		t.Fatal(err)
	}
	if n, err := r.ImportLegacy(legacy); err != nil || n != 0 {
		t.Fatalf("second import = %d, %v", n, err)
	}
	if all, _ := r.LoadAll(); len(all) != 2 {
		t.Fatalf("%d connections after re-import", len(all))
	}
}

func TestImportLegacyLeavesOldFileReadableForOldVersions(t *testing.T) {
	dir := t.TempDir()
	legacy, _ := legacyStore(t, dir, "one")
	before, _ := os.ReadFile(filepath.Join(dir, "connections.json"))
	_, r := openRepo(t, filepath.Join(dir, "v.db"))
	if _, err := r.ImportLegacy(legacy); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "connections.json"))
	if !bytes.Equal(before, after) {
		t.Fatal("import modified connections.json")
	}
}

type brokenSource struct{ err error }

func (b brokenSource) LoadAll() ([]types.ConnectionConfig, error) { return nil, b.err }

func TestImportLegacyRetriesAfterUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	d, r := openRepo(t, filepath.Join(dir, "v.db"))
	if _, err := r.ImportLegacy(brokenSource{fmt.Errorf("damaged")}); err == nil {
		t.Fatal("import of an unreadable file reported success")
	}
	if _, done, _ := d.GetKV(context.Background(), legacyImportedKey); done {
		t.Fatal("unreadable file marked as imported")
	}
	legacy, _ := legacyStore(t, dir, "later")
	if n, err := r.ImportLegacy(legacy); err != nil || n != 1 {
		t.Fatalf("retry = %d, %v", n, err)
	}
}

func TestImportLegacyRunsOnceAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	legacy, _ := legacyStore(t, dir, "a", "b", "c")
	path := filepath.Join(dir, "v.db")
	repos := make([]*ConnectionRepo, 4)
	for i := range repos {
		_, repos[i] = openRepo(t, path)
	}
	var wg sync.WaitGroup
	counts := make([]int, len(repos))
	for i, r := range repos {
		wg.Add(1)
		go func(i int, r *ConnectionRepo) {
			defer wg.Done()
			n, err := r.ImportLegacy(legacy)
			if err != nil {
				t.Error(err)
			}
			counts[i] = n
		}(i, r)
	}
	wg.Wait()
	total := 0
	for _, c := range counts {
		total += c
	}
	if total != 3 {
		t.Fatalf("imported %d connections in total, want 3 (%v)", total, counts)
	}
	if all, _ := repos[0].LoadAll(); len(all) != 3 {
		t.Fatalf("%d connections", len(all))
	}
}
