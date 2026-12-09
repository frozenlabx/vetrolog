package db

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"vetrolog/internal/db/types"
)

// PasswordMask is the placeholder returned on API calls to protect stored passwords
const PasswordMask = "••••••••"

// Store handles encrypted persistent storage of database connection profiles
type Store struct {
	mu        sync.RWMutex
	filePath  string
	key       []byte
	legacyKey []byte
}

// NewStoreWithPath initializes connection store at a specified file path
func NewStoreWithPath(filePath string) (*Store, error) {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	// Legacy static key for backward-compatibility with older installations
	hLegacy := sha256.New()
	hLegacy.Write([]byte(filePath + "-vetrolog-secrets-salt-v1"))
	legacyKey := hLegacy.Sum(nil)

	// Machine-unique key stored with 0600 permissions
	machineKey, err := getOrCreateMachineKey(dir)
	if err != nil {
		return &Store{
			filePath:  filePath,
			key:       legacyKey,
			legacyKey: legacyKey,
		}, nil
	}

	h := sha256.New()
	h.Write(machineKey)
	h.Write([]byte("::vetrolog-master-secrets::"))
	h.Write([]byte(filePath))
	key := h.Sum(nil)

	return &Store{
		filePath:  filePath,
		key:       key,
		legacyKey: legacyKey,
	}, nil
}

// getOrCreateMachineKey returns this machine's secret key, creating it once.
// Several VetroLog processes (the desktop app and the VS Code daemon) can start
// together, so the key is published with an exclusive hard link: exactly one
// process creates it and every process then uses that same key. A key that
// could not be saved is never used, since secrets encrypted with it would be
// unreadable after a restart.
func getOrCreateMachineKey(dir string) ([]byte, error) {
	keyFile := filepath.Join(dir, ".vetrolog.key")
	if data, err := os.ReadFile(keyFile); err == nil && len(data) >= 32 {
		return data, nil
	}

	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".vetrolog.key.tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}

	// Link fails if another process created the key first; use theirs.
	if err := os.Link(tmpName, keyFile); err != nil && !errors.Is(err, os.ErrExist) {
		// No hard links on this file system: create the key exclusively.
		if err := createExclusive(keyFile, raw); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	if len(data) < 32 {
		return nil, fmt.Errorf("machine key %s is too short", keyFile)
	}
	return data, nil
}

func createExclusive(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// NewStore initializes connection store at ~/.vetrolog/connections.json
func NewStore() (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	return NewStoreWithPath(filepath.Join(home, ".vetrolog", "connections.json"))
}

// ListSummaries returns sanitized profiles for UI presentation
func (s *Store) ListSummaries() ([]types.ConnectionSummary, error) {
	configs, err := s.LoadAll()
	if err != nil {
		return nil, err
	}

	summaries := make([]types.ConnectionSummary, len(configs))
	for i, c := range configs {
		hasSSH := c.SSH != nil && c.SSH.Enabled
		summaries[i] = types.ConnectionSummary{
			ID:          c.ID,
			Name:        c.Name,
			Engine:      c.Engine,
			Host:        c.Host,
			Port:        c.Port,
			Database:    c.Database,
			ColorTag:    c.ColorTag,
			Environment: c.Environment,
			SafeMode:    c.SafeMode,
			FilePath:    c.FilePath,
			HasSSH:      hasSSH,
			UpdatedAt:   c.UpdatedAt,
		}
	}
	return summaries, nil
}

// LoadAll reads and decrypts all saved connections
func (s *Store) LoadAll() ([]types.ConnectionConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	list, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}
	for i := range list {
		s.decryptSecrets(&list[i])
	}
	return list, nil
}

// Get finds a single connection profile by ID
func (s *Store) Get(id string) (*types.ConnectionConfig, error) {
	all, err := s.LoadAll()
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if c.ID == id {
			return &c, nil
		}
	}
	return nil, fmt.Errorf("connection not found with id: %s", id)
}

// Save inserts or updates a connection configuration
func (s *Store) Save(cfg *types.ConnectionConfig) (*types.ConnectionSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Never write over a file that could not be read: that would delete
	// every other saved connection.
	all, err := s.loadAllLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now().UnixMilli()
	if cfg.ID == "" {
		cfg.ID = uuid.New().String()
		cfg.CreatedAt = now
	}
	cfg.UpdatedAt = now

	// Encrypt sensitive fields for disk writing (only if new plaintext password was provided)
	toSave := *cfg
	if toSave.SSH != nil {
		sshCopy := *toSave.SSH
		toSave.SSH = &sshCopy
	}
	if err := s.encryptSecrets(&toSave); err != nil {
		// Refuse to save rather than write a secret in plain text.
		return nil, fmt.Errorf("could not encrypt the connection's secrets: %w", err)
	}

	found := false
	for i := range all {
		if all[i].ID == cfg.ID {
			// If incoming password is empty or masked, preserve already saved encrypted password
			if (toSave.Password == "" || toSave.Password == PasswordMask) && all[i].Password != "" {
				toSave.Password = all[i].Password
			}
			if toSave.SSH != nil && all[i].SSH != nil {
				if (toSave.SSH.Password == "" || toSave.SSH.Password == PasswordMask) && all[i].SSH.Password != "" {
					toSave.SSH.Password = all[i].SSH.Password
				}
				if (toSave.SSH.Passphrase == "" || toSave.SSH.Passphrase == PasswordMask) && all[i].SSH.Passphrase != "" {
					toSave.SSH.Passphrase = all[i].SSH.Passphrase
				}
				if toSave.SSH.PrivateKey == PasswordMask && all[i].SSH.PrivateKey != "" {
					toSave.SSH.PrivateKey = all[i].SSH.PrivateKey
				}
			}
			if toSave.CreatedAt == 0 && all[i].CreatedAt != 0 {
				toSave.CreatedAt = all[i].CreatedAt
			}
			all[i] = toSave
			found = true
			break
		}
	}
	if !found {
		all = append(all, toSave)
	}

	if err := s.writeAllLocked(all); err != nil {
		return nil, err
	}

	return &types.ConnectionSummary{
		ID:          cfg.ID,
		Name:        cfg.Name,
		Engine:      cfg.Engine,
		Host:        cfg.Host,
		Port:        cfg.Port,
		Database:    cfg.Database,
		ColorTag:    cfg.ColorTag,
		Environment: cfg.Environment,
		SafeMode:    cfg.SafeMode,
		FilePath:    cfg.FilePath,
		HasSSH:      cfg.SSH != nil && cfg.SSH.Enabled,
		UpdatedAt:   cfg.UpdatedAt,
	}, nil
}

// Delete removes a connection by ID
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	all, err := s.loadAllLocked()
	if err != nil {
		return err
	}

	filtered := make([]types.ConnectionConfig, 0, len(all))
	for _, c := range all {
		if c.ID != id {
			filtered = append(filtered, c)
		}
	}

	return s.writeAllLocked(filtered)
}

func (s *Store) backupPath() string { return s.filePath + ".bak" }

// loadAllLocked reads the stored (still encrypted) connections. If the file is
// damaged it falls back to the copy kept from before the last save, and if
// that is damaged too it returns an error, so callers never treat a damaged
// file as "no connections".
func (s *Store) loadAllLocked() ([]types.ConnectionConfig, error) {
	list, err := readConnectionsFile(s.filePath)
	if err == nil {
		return list, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return []types.ConnectionConfig{}, nil
	}
	if backup, bErr := readConnectionsFile(s.backupPath()); bErr == nil {
		log.Printf("[Store] %s is unreadable (%v); using the backup from before the last save", s.filePath, err)
		return backup, nil
	}
	return nil, fmt.Errorf("saved connections file %s is damaged and was left untouched: %w", s.filePath, err)
}

func readConnectionsFile(path string) ([]types.ConnectionConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	list := []types.ConnectionConfig{}
	if len(strings.TrimSpace(string(data))) == 0 {
		return list, nil
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// writeAllLocked replaces the connections file atomically: the new content is
// written and flushed to a temporary file which is then renamed over the old
// one, so a crash or full disk can never leave a half-written file. The
// previous version is kept as a backup.
func (s *Store) writeAllLocked(list []types.ConnectionConfig) error {
	if list == nil {
		list = []types.ConnectionConfig{}
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.filePath)
	tmp, err := os.CreateTemp(dir, filepath.Base(s.filePath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	// Keep the current file (if it is readable) as the backup.
	if current, err := os.ReadFile(s.filePath); err == nil && json.Valid(current) {
		_ = writeFileSynced(s.backupPath(), current)
	}
	return os.Rename(tmpName, s.filePath)
}

func writeFileSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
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

// encryptedPrefix marks secrets stored in a field that may also hold plain,
// non-secret text (an SSH private key field holds either a file path or the
// key itself).
const encryptedPrefix = "enc:v1:"

// encryptSecrets encrypts cfg's secret fields in place. Masked or empty
// values are left as they are (Save keeps the stored secret for those).
func (s *Store) encryptSecrets(cfg *types.ConnectionConfig) error {
	enc := func(v *string) error {
		if *v == "" || *v == PasswordMask {
			return nil
		}
		out, err := s.encrypt(*v)
		if err != nil {
			return err
		}
		*v = out
		return nil
	}
	if err := enc(&cfg.Password); err != nil {
		return err
	}
	if cfg.SSH != nil {
		if err := enc(&cfg.SSH.Password); err != nil {
			return err
		}
		if err := enc(&cfg.SSH.Passphrase); err != nil {
			return err
		}
		if isInlinePrivateKey(cfg.SSH.PrivateKey) {
			out, err := s.encrypt(cfg.SSH.PrivateKey)
			if err != nil {
				return err
			}
			cfg.SSH.PrivateKey = encryptedPrefix + out
		}
	}
	return nil
}

// decryptSecrets decrypts cfg's secret fields in place. A secret that cannot
// be decrypted (for example after the key file was deleted) is cleared rather
// than handed on as if it were the password; the stored value stays on disk
// until the user enters the secret again.
func (s *Store) decryptSecrets(cfg *types.ConnectionConfig) {
	dec := func(v *string, what string) {
		if *v == "" {
			return
		}
		plain, err := s.decrypt(*v)
		if err != nil {
			log.Printf("[Store] cannot decrypt the %s of connection %q; it must be entered again", what, cfg.Name)
			*v = ""
			return
		}
		*v = plain
	}
	dec(&cfg.Password, "password")
	if cfg.SSH != nil {
		dec(&cfg.SSH.Password, "SSH password")
		dec(&cfg.SSH.Passphrase, "SSH key passphrase")
		if strings.HasPrefix(cfg.SSH.PrivateKey, encryptedPrefix) {
			v := strings.TrimPrefix(cfg.SSH.PrivateKey, encryptedPrefix)
			dec(&v, "SSH private key")
			cfg.SSH.PrivateKey = v
		}
	}
}

// isInlinePrivateKey reports whether an SSH key field holds the key itself
// (which is secret) rather than a path to a key file.
func isInlinePrivateKey(v string) bool {
	return strings.Contains(v, "-----BEGIN") && !strings.HasPrefix(v, encryptedPrefix)
}

func (s *Store) encrypt(text string) (string, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(text), nil)
	return hex.EncodeToString(ciphertext), nil
}

func (s *Store) decrypt(encoded string) (string, error) {
	// Try decrypting with machine-unique key
	res, err := s.decryptWithKey(encoded, s.key)
	if err == nil {
		return res, nil
	}
	// Fallback to legacy static key to ensure seamless migration of existing profiles
	if len(s.legacyKey) > 0 {
		if legacyRes, legacyErr := s.decryptWithKey(encoded, s.legacyKey); legacyErr == nil {
			return legacyRes, nil
		}
	}
	return "", err
}

func (s *Store) decryptWithKey(encoded string, key []byte) (string, error) {
	data, err := hex.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonceSize := gcm.NonceSize()
	if len(data) < nonceSize {
		return "", fmt.Errorf("ciphertext too short")
	}
	nonce, ciphertext := data[:nonceSize], data[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}
