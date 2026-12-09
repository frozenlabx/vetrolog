package crypto

import (
	"crypto/hpke"
	"errors"
)

// Wrapped vault key:
//
//	"VW" | version (1) | alg (1) | HPKE encapsulated key + ciphertext
//
// alg 1 = HPKE with KEM ML-KEM-768+X25519, KDF HKDF-SHA256, AEAD
// ChaCha20-Poly1305 (RFC 9180, base mode). The HPKE info binds the vault,
// key version and recipient, so a wrapped key handed to another recipient
// or relabeled fails to unwrap.
const (
	wrapVersion   = 1
	algHPKEHybrid = 1
)

// Grantee types.
const (
	GranteeDevice   = "device"
	GranteeUser     = "user"
	GranteeRecovery = "recovery"
)

// Grant says who a vault key version is wrapped to.
type Grant struct {
	VaultID     string
	KeyVersion  uint32
	GranteeType string // GranteeDevice, GranteeUser, GranteeRecovery
	GranteeID   string // device id, user id, or the user id for recovery
}

func (g Grant) info() []byte {
	return lp([]byte("vetrolog.wrap.v1"), []byte(g.VaultID), u32(g.KeyVersion), []byte(g.GranteeType), []byte(g.GranteeID))
}

func kem() hpke.KEM { return hpke.MLKEM768X25519() }

// EncPublicKeySize is a device's or recovery key's HPKE public key size.
const EncPublicKeySize = 1216

// WrapVaultKey wraps vk for the holder of recipient (an HPKE public key in
// its serialized form, EncPublicKeySize bytes).
func WrapVaultKey(recipient []byte, vk VaultKey, g Grant) ([]byte, error) {
	if g.KeyVersion != vk.Version {
		return nil, errors.New("grant key version does not match the key")
	}
	pub, err := kem().NewPublicKey(recipient)
	if err != nil {
		return nil, err
	}
	ct, err := hpke.Seal(pub, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), g.info(), vk.key[:])
	if err != nil {
		return nil, err
	}
	return append([]byte{'V', 'W', wrapVersion, algHPKEHybrid}, ct...), nil
}

// UnwrapVaultKey recovers a vault key wrapped to priv for grant g.
func UnwrapVaultKey(priv hpke.PrivateKey, wrapped []byte, g Grant) (VaultKey, error) {
	if len(wrapped) < 4 || wrapped[0] != 'V' || wrapped[1] != 'W' || wrapped[2] != wrapVersion || wrapped[3] != algHPKEHybrid {
		return VaultKey{}, ErrDecrypt
	}
	key, err := hpke.Open(priv, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), g.info(), wrapped[4:])
	if err != nil {
		return VaultKey{}, ErrDecrypt
	}
	return VaultKeyFromBytes(g.KeyVersion, key)
}
