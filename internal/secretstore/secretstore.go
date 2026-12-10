// Package secretstore keeps this device's secret keys.
//
// Today keys live in private files under ~/.vetrolog/keys (directory 0700,
// files 0600). The OS keychain is the intended home once release builds are
// code-signed; unsigned apps make macOS ask for keychain access after every
// update, and the VS Code daemon would be asked separately.
package secretstore

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// Store gives out named secret keys.
type Store interface {
	// GetOrCreate returns the key called name, creating a random key of size
	// bytes the first time. Concurrent callers, in this or another process,
	// all get the same key.
	GetOrCreate(name string, size int) ([]byte, error)
}

// FileStore keeps each key in its own private file.
type FileStore struct {
	dir string
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// NewFileStore keeps keys in dir, created with mode 0700 if missing.
func NewFileStore(dir string) (*FileStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Tighten a directory created earlier with looser permissions.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	return &FileStore{dir: dir}, nil
}

// GetOrCreate implements Store. A new key is published with an exclusive hard
// link (or O_EXCL where links are unsupported), so exactly one process
// creates it, and a key that could not be saved is never returned.
func (f *FileStore) GetOrCreate(name string, size int) ([]byte, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid key name %q", name)
	}
	if size < 16 {
		return nil, fmt.Errorf("key size %d is too small", size)
	}
	path := filepath.Join(f.dir, name+".key")
	if data, err := os.ReadFile(path); err == nil {
		return checkSize(path, data, size)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	raw := make([]byte, size)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(f.dir, "."+name+".tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := writeAndSync(tmp, raw); err != nil {
		return nil, err
	}
	if err := os.Link(tmpName, path); err != nil && !errors.Is(err, os.ErrExist) {
		if err := createExclusive(path, raw); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return checkSize(path, data, size)
}

func checkSize(path string, data []byte, size int) ([]byte, error) {
	if len(data) != size {
		return nil, fmt.Errorf("key file %s has %d bytes, want %d", path, len(data), size)
	}
	return data, nil
}

func writeAndSync(f *os.File, data []byte) error {
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func createExclusive(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := writeAndSync(f, data); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// Get returns the secret saved under name with Put, or nil if none.
func (f *FileStore) Get(name string) ([]byte, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid secret name %q", name)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, name+".secret"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Put saves (replaces) the secret called name, atomically.
func (f *FileStore) Put(name string, data []byte) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	tmp, err := os.CreateTemp(f.dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := writeAndSync(tmp, data); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(f.dir, name+".secret"))
}

// DeleteKey removes the key called name made by GetOrCreate, so the next
// GetOrCreate makes a new one. Never use it on a key that encrypts data.
func (f *FileStore) DeleteKey(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid key name %q", name)
	}
	err := os.Remove(filepath.Join(f.dir, name+".key"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Delete removes the secret called name (no error if it does not exist).
func (f *FileStore) Delete(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	err := os.Remove(filepath.Join(f.dir, name+".secret"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
