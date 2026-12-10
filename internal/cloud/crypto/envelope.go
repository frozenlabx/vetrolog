package crypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

// Item envelope:
//
//	"VL" | version (1) | alg (1) | key_version (4, big endian) | nonce (24) | ciphertext
//
// alg 1 = XChaCha20-Poly1305. The AEAD's associated data binds the header
// and the item's place (vault, id, type), so an envelope copied to another
// item, vault or type, or relabeled with another key version, fails.
//
// Plaintext is length-prefixed and zero-padded to a multiple of PadBlock,
// so the server learns only a rough size.
const (
	envelopeVersion   = 1
	algXChaCha20      = 1
	envelopeHeaderLen = 2 + 1 + 1 + 4 + chacha20poly1305.NonceSizeX
	// PadBlock is the padding granularity of item plaintexts.
	PadBlock = 256
	// MaxItemPlaintext bounds one item (well above the server quota).
	MaxItemPlaintext = 16 << 20
)

// VaultKey encrypts a vault's items. Version increases on every rotation.
type VaultKey struct {
	Version uint32
	key     [32]byte
}

// NewVaultKey makes a random vault key.
func NewVaultKey(version uint32) (VaultKey, error) {
	vk := VaultKey{Version: version}
	_, err := rand.Read(vk.key[:])
	return vk, err
}

// VaultKeyFromBytes rebuilds a key from its 32 bytes (after unwrapping).
func VaultKeyFromBytes(version uint32, b []byte) (VaultKey, error) {
	if len(b) != 32 {
		return VaultKey{}, errors.New("vault key must be 32 bytes")
	}
	vk := VaultKey{Version: version}
	copy(vk.key[:], b)
	return vk, nil
}

// Bytes returns the raw key, for sealing it into the key chain when the
// vault key rotates. Handle with care.
func (vk VaultKey) Bytes() []byte { return append([]byte(nil), vk.key[:]...) }

// ItemRef is where an item lives; it is bound into its envelope.
type ItemRef struct {
	VaultID  string
	ItemID   string
	ItemType string
}

func itemAAD(header []byte, ref ItemRef) []byte {
	return lp([]byte("vetrolog.item.v1"), header, []byte(ref.VaultID), []byte(ref.ItemID), []byte(ref.ItemType))
}

func pad(plaintext []byte) []byte {
	n := 4 + len(plaintext)
	size := (n + PadBlock - 1) / PadBlock * PadBlock
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out, uint32(len(plaintext)))
	copy(out[4:], plaintext)
	return out
}

func unpad(p []byte) ([]byte, error) {
	if len(p) < 4 || len(p)%PadBlock != 0 {
		return nil, ErrDecrypt
	}
	n := binary.BigEndian.Uint32(p)
	if uint64(n) > uint64(len(p)-4) {
		return nil, ErrDecrypt
	}
	for _, b := range p[4+n:] {
		if b != 0 {
			return nil, ErrDecrypt
		}
	}
	return p[4 : 4+n], nil
}

// SealItem encrypts an item's plaintext.
func SealItem(vk VaultKey, ref ItemRef, plaintext []byte) ([]byte, error) {
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return sealItem(vk, ref, plaintext, nonce)
}

func sealItem(vk VaultKey, ref ItemRef, plaintext, nonce []byte) ([]byte, error) {
	if len(plaintext) > MaxItemPlaintext {
		return nil, fmt.Errorf("item too large (%d bytes)", len(plaintext))
	}
	aead, err := chacha20poly1305.NewX(vk.key[:])
	if err != nil {
		return nil, err
	}
	header := make([]byte, 0, envelopeHeaderLen)
	header = append(header, 'V', 'L', envelopeVersion, algXChaCha20)
	header = binary.BigEndian.AppendUint32(header, vk.Version)
	header = append(header, nonce...)
	return aead.Seal(header, nonce, pad(plaintext), itemAAD(header, ref)), nil
}

// EnvelopeKeyVersion reads which key version sealed an envelope (to pick
// the key) without decrypting it.
func EnvelopeKeyVersion(env []byte) (uint32, error) {
	if len(env) < envelopeHeaderLen || env[0] != 'V' || env[1] != 'L' || env[2] != envelopeVersion || env[3] != algXChaCha20 {
		return 0, ErrDecrypt
	}
	return binary.BigEndian.Uint32(env[4:8]), nil
}

// OpenItem decrypts an envelope made by SealItem for the same ref.
func OpenItem(vk VaultKey, ref ItemRef, env []byte) ([]byte, error) {
	ver, err := EnvelopeKeyVersion(env)
	if err != nil || ver != vk.Version {
		return nil, ErrDecrypt
	}
	aead, err := chacha20poly1305.NewX(vk.key[:])
	if err != nil {
		return nil, err
	}
	header := env[:envelopeHeaderLen]
	nonce := header[8:]
	p, err := aead.Open(nil, nonce, env[envelopeHeaderLen:], itemAAD(header, ref))
	if err != nil {
		return nil, ErrDecrypt
	}
	return unpad(p)
}
