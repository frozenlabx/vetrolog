package protocol

import (
	"encoding/binary"
	"time"
)

// Item is an encrypted item as the server stores it. The server sees its id,
// type, revision, key version, size and who wrote it; never its contents.
type Item struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Rev        int64     `json:"rev"` // the vault seq of its last change
	KeyVersion int       `json:"key_version"`
	Ciphertext []byte    `json:"ciphertext,omitempty"` // nil when deleted
	Deleted    bool      `json:"deleted"`
	UpdatedBy  string    `json:"updated_by,omitempty"` // device id
	UpdatedAt  time.Time `json:"updated_at"`
}

// Changes is GET /v1/vaults/{id}/changes?since=N: the items changed after
// seq N, oldest first. Pass Seq as the next since. More means another page.
type Changes struct {
	Items             []Item `json:"items"`
	Seq               int64  `json:"seq"`
	More              bool   `json:"more"`
	CurrentKeyVersion int    `json:"current_key_version"`
	Rotating          bool   `json:"rotating"`
}

// Write is one change in a batch. BaseRev is the revision the change was
// made from (0 for a new item); if the item changed since, the write is not
// applied and the current item comes back as a conflict.
type Write struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	BaseRev    int64  `json:"base_rev"`
	KeyVersion int    `json:"key_version"`
	Ciphertext []byte `json:"ciphertext,omitempty"`
	Deleted    bool   `json:"deleted"`
}

// BatchRequest is POST /v1/vaults/{id}/batch, sent with an Idempotency-Key
// header so a retry after a lost response is not applied twice.
type BatchRequest struct {
	Writes []Write `json:"writes"`
}

// WriteResult is the outcome of one write: applied (Rev is the new
// revision) or a conflict (Current is the item as it is now; nil if it
// does not exist).
type WriteResult struct {
	ID       string `json:"id"`
	Rev      int64  `json:"rev,omitempty"`
	Conflict bool   `json:"conflict,omitempty"`
	Current  *Item  `json:"current,omitempty"`
}

// BatchResult answers a batch.
type BatchResult struct {
	Seq     int64         `json:"seq"`
	Results []WriteResult `json:"results"`
}

// Batch limits: a batch must fit the API's 1 MiB request limit once its
// ciphertext is base64-encoded.
const (
	MaxBatchWrites = 100
	MaxBatchBytes  = 640 << 10 // sum of ciphertext sizes
	MaxItemTypeLen = 32
)

// IdempotencyKeyHeader makes a write safe to retry.
const IdempotencyKeyHeader = "Idempotency-Key"

// ItemVersion is one stored revision of an item (history).
type ItemVersion struct {
	Rev        int64     `json:"rev"`
	KeyVersion int       `json:"key_version"`
	Ciphertext []byte    `json:"ciphertext,omitempty"`
	Deleted    bool      `json:"deleted"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Snapshot is GET /v1/vaults/{id}/snapshot?at=RFC3339: every item as it
// was at that time (deleted items left out). Restoring writes them back as
// new revisions.
type Snapshot struct {
	At    time.Time `json:"at"`
	Items []Item    `json:"items"`
}

// KeyChainEntry is an old vault key version sealed under the next one, so
// devices that only hold the newest key can still read history.
type KeyChainEntry struct {
	VaultID    string `json:"vault_id"`
	KeyVersion int    `json:"key_version"` // the old version
	Sealed     []byte `json:"sealed"`      // an item envelope under key_version+1
}

// RotationBeginRequest is POST /v1/vaults/{id}/rotation/begin: the new key
// version wrapped to every active device and to the recovery key, and the
// old key sealed under the new one. From then on, writes must use the new
// version; the rotating device re-encrypts every item, then commits.
type RotationBeginRequest struct {
	NewKeyVersion int            `json:"new_key_version"`
	Grants        []WrappedGrant `json:"grants"`
	Chain         []byte         `json:"chain"`
}

// MaxChainSize bounds a sealed old key.
const MaxChainSize = 1024

// Item types the app syncs. The server accepts any lowercase name.
const (
	TypeConnection     = "connection"
	TypeSavedQuery     = "saved_query"
	TypeSetting        = "setting"
	TypeWorkspaceState = "workspace_state"
	TypeVaultKey       = "vault_key" // key chain entries (never stored as items)
)

// Sync problem codes.
const (
	CodeStaleKeyVersion    = "stale_key_version"    // the vault key rotated: reload keys, re-encrypt, retry
	CodeQuotaExceeded      = "quota_exceeded"       // the vault is full
	CodeResyncRequired     = "resync_required"      // start over from since=0
	CodeRotationInProgress = "rotation_in_progress" // another rotation is running
	CodeRotationIncomplete = "rotation_incomplete"  // items still use the old key
)

// EnvelopeKeyVersion reads the key version from an item envelope's header
// ("VL" | version | alg | key_version), so the server can check a write's
// declared key version without being able to decrypt it.
func EnvelopeKeyVersion(env []byte) (int, bool) {
	if len(env) < 8 || env[0] != 'V' || env[1] != 'L' || env[2] != 1 || env[3] != 1 {
		return 0, false
	}
	return int(binary.BigEndian.Uint32(env[4:8])), true
}
