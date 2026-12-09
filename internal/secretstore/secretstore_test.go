package secretstore

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestGetOrCreateIsStableAndPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keys")
	s, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	k1, err := s.GetOrCreate("local-data", 32)
	if err != nil || len(k1) != 32 {
		t.Fatalf("%v %v", k1, err)
	}
	s2, _ := NewFileStore(dir)
	k2, err := s2.GetOrCreate("local-data", 32)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatal("key changed between opens")
	}
	if other, _ := s.GetOrCreate("other", 32); bytes.Equal(other, k1) {
		t.Fatal("different names share a key")
	}
	if info, _ := os.Stat(dir); info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %o", info.Mode().Perm())
	}
	if info, _ := os.Stat(filepath.Join(dir, "local-data.key")); info.Mode().Perm() != 0o600 {
		t.Errorf("key mode %o", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("unexpected files: %v", entries)
	}
}

func TestGetOrCreateConcurrentCallersShareOneKey(t *testing.T) {
	dir := t.TempDir()
	const n = 24
	keys := make([][]byte, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := NewFileStore(dir) // separate instances, like separate processes
			if err != nil {
				t.Error(err)
				return
			}
			k, err := s.GetOrCreate("local-data", 32)
			if err != nil {
				t.Error(err)
			}
			keys[i] = k
		}(i)
	}
	wg.Wait()
	for i := range keys {
		if !bytes.Equal(keys[i], keys[0]) {
			t.Fatal("concurrent callers got different keys")
		}
	}
}

func TestGetOrCreateRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewFileStore(dir)
	for _, name := range []string{"", "../escape", "a/b", "UPPER", ".hidden"} {
		if _, err := s.GetOrCreate(name, 32); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	if _, err := s.GetOrCreate("small", 8); err == nil {
		t.Error("tiny key accepted")
	}
	// A truncated key file is an error, never a silently shorter key.
	if err := os.WriteFile(filepath.Join(dir, "short.key"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreate("short", 32); err == nil {
		t.Error("truncated key file accepted")
	}
}
