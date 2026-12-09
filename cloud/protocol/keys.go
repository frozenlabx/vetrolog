package protocol

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"time"
)

// Grantee types of a wrapped vault key.
const (
	GranteeDevice   = "device"
	GranteeUser     = "user"
	GranteeRecovery = "recovery"
)

// WrappedGrant is a vault key version wrapped (by a device) to one grantee.
// The server stores it and checks its signature; it cannot unwrap it.
type WrappedGrant struct {
	VaultID     string `json:"vault_id"`
	KeyVersion  int    `json:"key_version"`
	GranteeType string `json:"grantee_type"`
	GranteeID   string `json:"grantee_id"`
	WrappedKey  []byte `json:"wrapped_key"`
	Signature   []byte `json:"signature"`            // by the granting device's Ed25519 key
	GrantedBy   string `json:"granted_by,omitempty"` // set by the server
}

// MaxWrappedKeySize bounds a wrapped key (HPKE hybrid: ~1.1 KB).
const MaxWrappedKeySize = 2048

// lp appends length-prefixed fields to b (as the app's crypto package does).
func lp(b []byte, fields ...[]byte) []byte {
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// GrantStatement is what a granting device signs. It must match the app's
// crypto.SignGrant byte for byte (both are tested against one vector).
func GrantStatement(g WrappedGrant) []byte {
	sum := sha256.Sum256(g.WrappedKey)
	return lp([]byte("vetrolog.grant.v1"), []byte(g.VaultID), binary.BigEndian.AppendUint32(nil, uint32(g.KeyVersion)),
		[]byte(g.GranteeType), []byte(g.GranteeID), sum[:])
}

// VerifyGrant checks a grant's signature.
func VerifyGrant(signer []byte, g WrappedGrant) bool {
	return len(signer) == ed25519.PublicKeySize && ed25519.Verify(signer, GrantStatement(g), g.Signature)
}

// VerifyRecoveryChallenge checks the answer to a recovery challenge.
func VerifyRecoveryChallenge(authPublicKey, challenge, signature []byte) bool {
	return len(authPublicKey) == ed25519.PublicKeySize &&
		ed25519.Verify(authPublicKey, lp([]byte("vetrolog.recovery.challenge.v1"), challenge), signature)
}

// CryptoSetupRequest is POST /v1/crypto/setup, sent once by the account's
// first device: public keys, and the first vault key wrapped to that device
// and to the recovery key.
type CryptoSetupRequest struct {
	AccountEncPublicKey   []byte         `json:"account_enc_pubkey"`
	AccountSignPublicKey  []byte         `json:"account_sign_pubkey"`
	RecoveryKEMPublicKey  []byte         `json:"recovery_kem_pubkey"`
	RecoveryAuthPublicKey []byte         `json:"recovery_auth_pubkey"`
	VaultID               string         `json:"vault_id"`
	Grants                []WrappedGrant `json:"grants"`
}

// Vault is a vault the caller can use.
type Vault struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	CurrentKeyVersion int    `json:"current_key_version"`
	Rotating          bool   `json:"rotating"`
}

// DevicePublic is another device's public information (for checking grant
// signatures and approving devices).
type DevicePublic struct {
	Device
	EncPublicKey  []byte `json:"enc_pubkey"`
	SignPublicKey []byte `json:"sign_pubkey"`
}

// Keys is GET /v1/crypto/keys: everything the calling device needs to get
// its vault keys.
type Keys struct {
	SetupDone            bool           `json:"setup_done"`
	RecoveryConfirmed    bool           `json:"recovery_confirmed"`
	RecoveryKEMPublicKey []byte         `json:"recovery_kem_pubkey,omitempty"`
	Vaults               []Vault        `json:"vaults"`
	Grants               []WrappedGrant `json:"grants"` // wrapped to this device
	Devices              []DevicePublic `json:"devices"`
	// Older key versions, each sealed under the next (read history).
	KeyChain []KeyChainEntry `json:"key_chain"`
}

// ApproveDeviceRequest is POST /v1/devices/{id}/approve: the current vault
// keys wrapped to the new device.
type ApproveDeviceRequest struct {
	Grants []WrappedGrant `json:"grants"`
}

// RenameDeviceRequest is PATCH /v1/devices/{id}.
type RenameDeviceRequest struct {
	Name string `json:"name"`
}

// RecoveryChallenge is POST /v1/crypto/recovery/challenge.
type RecoveryChallenge struct {
	ChallengeID string    `json:"challenge_id"`
	Challenge   []byte    `json:"challenge"`
	ExpiresAt   time.Time `json:"expires_at"`
	// The vault keys wrapped to the recovery key (useless without it).
	Grants []WrappedGrant `json:"grants"`
}

// RecoveryCompleteRequest is POST /v1/crypto/recovery/complete: proof of
// the recovery key, and the vault keys (unwrapped with it) wrapped to the
// recovering device.
type RecoveryCompleteRequest struct {
	ChallengeID string         `json:"challenge_id"`
	Signature   []byte         `json:"signature"`
	Grants      []WrappedGrant `json:"grants"`
}

// RecoveryRotateRequest is PUT /v1/crypto/recovery: a new recovery key's
// public keys and the vault keys wrapped to it.
type RecoveryRotateRequest struct {
	KEMPublicKey  []byte         `json:"kem_pubkey"`
	AuthPublicKey []byte         `json:"auth_pubkey"`
	Grants        []WrappedGrant `json:"grants"`
}

// RevokeDeviceResponse tells the revoking device to rotate vault keys.
type RevokeDeviceResponse struct {
	RotationRequired bool `json:"rotation_required"`
}

// More problem codes.
const (
	CodeDeviceNotApproved = "device_not_approved" // wait for approval or use the recovery key
	CodeAlreadySetUp      = "already_set_up"
	CodeNotSetUp          = "not_set_up"
	CodeBadGrant          = "bad_grant"
	CodeNotFound          = "not_found"
)
