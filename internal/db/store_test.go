package db

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"vetrolog/internal/db/types"
)

const testPEM = "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n"

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStoreWithPath(filepath.Join(t.TempDir(), "connections.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func secretConn(name string) *types.ConnectionConfig {
	return &types.ConnectionConfig{
		Name: name, Engine: types.EnginePostgres, Host: "db.internal", Port: 5432, User: "app",
		Password: "pw-" + name,
		SSH: &types.SSHTunnelConfig{
			Enabled: true, Host: "bastion", Port: 22, User: "ops", AuthMethod: "private_key",
			PrivateKey: testPEM, Passphrase: "pass-" + name, Password: "sshpw-" + name,
		},
	}
}

func readRaw(t *testing.T, s *Store) []byte {
	t.Helper()
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStoreSecretsNeverHitDiskInPlainText(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save(secretConn("prod")); err != nil {
		t.Fatal(err)
	}
	raw := readRaw(t, s)
	for _, secret := range []string{"pw-prod", "sshpw-prod", "pass-prod", "BEGIN OPENSSH", "b3BlbnNzaC1rZXktdjEAAAAA"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("secret %q stored in plain text:\n%s", secret, raw)
		}
	}

	all, err := s.LoadAll()
	if err != nil || len(all) != 1 {
		t.Fatalf("LoadAll = %v, %v", all, err)
	}
	c := all[0]
	if c.Password != "pw-prod" || c.SSH.Password != "sshpw-prod" || c.SSH.Passphrase != "pass-prod" || c.SSH.PrivateKey != testPEM {
		t.Fatalf("secrets did not round-trip: %+v %+v", c, *c.SSH)
	}

	// A key file path is not secret and stays readable.
	cfg := secretConn("path")
	cfg.SSH.PrivateKey = "/home/ops/.ssh/id_ed25519"
	if _, err := s.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(readRaw(t, s), []byte("/home/ops/.ssh/id_ed25519")) {
		t.Error("key path was encrypted")
	}
}

func TestStoreRefusesToSaveWhenEncryptionFails(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save(secretConn("first")); err != nil {
		t.Fatal(err)
	}
	before := readRaw(t, s)

	s.key = []byte("bad") // AES rejects this key
	if _, err := s.Save(secretConn("second")); err == nil {
		t.Fatal("Save succeeded although the password could not be encrypted")
	}
	after := readRaw(t, s)
	if !bytes.Equal(before, after) {
		t.Fatal("file changed after a failed save")
	}
	if bytes.Contains(after, []byte("pw-second")) {
		t.Fatal("plain-text password written")
	}
}

func TestStoreDoesNotReturnCiphertextAsPassword(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save(secretConn("prod")); err != nil {
		t.Fatal(err)
	}
	var stored []types.ConnectionConfig
	if err := json.Unmarshal(readRaw(t, s), &stored); err != nil {
		t.Fatal(err)
	}
	ciphertext := stored[0].Password

	// A different key (e.g. the key file was deleted) cannot decrypt.
	other := newTestStore(t)
	other.filePath = s.filePath
	other.legacyKey = nil
	all, err := other.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if all[0].Password == ciphertext || all[0].Password != "" {
		t.Fatalf("undecryptable password returned as %q", all[0].Password)
	}
	if all[0].SSH.PrivateKey != "" {
		t.Fatalf("undecryptable private key returned as %q", all[0].SSH.PrivateKey)
	}

	// Saving that connection again without a new password keeps the stored one.
	cfg := all[0]
	cfg.Name = "renamed"
	if _, err := other.Save(&cfg); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(cfg.ID)
	if err != nil || got.Password != "pw-prod" || got.Name != "renamed" {
		t.Fatalf("stored password lost after re-save: %+v, %v", got, err)
	}
}

func TestStoreNeverOverwritesDamagedFile(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Save(secretConn("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(secretConn("b")); err != nil {
		t.Fatal(err)
	}

	// Damage the file and lose the backup too.
	damaged := []byte(`[{"id": "x", "name": `)
	if err := os.WriteFile(s.filePath, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.backupPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadAll(); err == nil {
		t.Fatal("LoadAll treated a damaged file as valid")
	}
	if _, err := s.Save(secretConn("c")); err == nil {
		t.Fatal("Save overwrote a damaged file")
	}
	if err := s.Delete("x"); err == nil {
		t.Fatal("Delete overwrote a damaged file")
	}
	if got, _ := os.ReadFile(s.filePath); !bytes.Equal(got, damaged) {
		t.Fatal("damaged file was modified")
	}
}

func TestStoreRecoversFromBackup(t *testing.T) {
	s := newTestStore(t)
	for _, n := range []string{"a", "b", "c"} {
		if _, err := s.Save(secretConn(n)); err != nil {
			t.Fatal(err)
		}
	}
	// The backup holds the state before the last save (a, b).
	if err := os.WriteFile(s.filePath, []byte("{garbage"), 0600); err != nil {
		t.Fatal(err)
	}
	all, err := s.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Password != "pw-a" || all[1].Password != "pw-b" {
		t.Fatalf("recovered %d connections: %+v", len(all), all)
	}
	// Saving from the recovered state writes a valid file again.
	if _, err := s.Save(secretConn("d")); err != nil {
		t.Fatal(err)
	}
	if all, err := s.LoadAll(); err != nil || len(all) != 3 {
		t.Fatalf("after repair: %d, %v", len(all), err)
	}
}

func TestStoreWritesAtomically(t *testing.T) {
	s := newTestStore(t)
	for _, n := range []string{"a", "b"} {
		if _, err := s.Save(secretConn(n)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(s.filePath))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
	info, err := os.Stat(s.filePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("connections file mode = %o, want 600", perm)
	}
	if info, err := os.Stat(s.backupPath()); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("backup missing or not private: %v", err)
	}
}

func TestStoreKeepsDeletedListEmptyNotNull(t *testing.T) {
	s := newTestStore(t)
	sum, err := s.Save(secretConn("only"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(sum.ID); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(readRaw(t, s))); got != "[]" {
		t.Fatalf("file after deleting the last connection = %q", got)
	}
	if all, err := s.LoadAll(); err != nil || len(all) != 0 {
		t.Fatalf("LoadAll = %v, %v", all, err)
	}
}

// The desktop app and the VS Code daemon can start at the same moment; they
// must end up with one shared machine key.
func TestMachineKeyIsSharedBetweenConcurrentStarts(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	keys := make([][]byte, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			keys[i], errs[i] = getOrCreateMachineKey(dir)
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if !bytes.Equal(keys[i], keys[0]) {
			t.Fatal("concurrent starts created different machine keys")
		}
	}
	onDisk, err := os.ReadFile(filepath.Join(dir, ".vetrolog.key"))
	if err != nil || !bytes.Equal(onDisk, keys[0]) {
		t.Fatal("returned key differs from the saved key")
	}
	if info, _ := os.Stat(filepath.Join(dir, ".vetrolog.key")); info.Mode().Perm() != 0600 {
		t.Errorf("key file mode = %o", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
}

func TestStoreStillReadsLegacyEncryptedSecrets(t *testing.T) {
	s := newTestStore(t)
	legacy := &Store{filePath: s.filePath, key: s.legacyKey}
	enc, err := legacy.encrypt("old-password")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal([]types.ConnectionConfig{{ID: "old", Name: "old", Engine: types.EnginePostgres, Password: enc}})
	if err := os.WriteFile(s.filePath, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("old")
	if err != nil || got.Password != "old-password" {
		t.Fatalf("legacy secret: %+v, %v", got, err)
	}
}
