package crypto

import (
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// DeviceKeys are a device's private keys. They never leave the device
// (stored in its secret store).
type DeviceKeys struct {
	Enc  hpke.PrivateKey    // vault keys are wrapped to its public key
	Sign ed25519.PrivateKey // signs grants and refresh requests
}

// NewDeviceKeys makes fresh device keys.
func NewDeviceKeys() (*DeviceKeys, error) {
	enc, err := kem().GenerateKey()
	if err != nil {
		return nil, err
	}
	_, sign, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &DeviceKeys{Enc: enc, Sign: sign}, nil
}

// EncPublic is the device's HPKE public key (EncPublicKeySize bytes).
func (d *DeviceKeys) EncPublic() []byte { return d.Enc.PublicKey().Bytes() }

// SignPublic is the device's Ed25519 public key.
func (d *DeviceKeys) SignPublic() ed25519.PublicKey { return d.Sign.Public().(ed25519.PublicKey) }

// Fingerprint is what users compare before approving this device.
func (d *DeviceKeys) Fingerprint() string { return Fingerprint(d.EncPublic(), d.SignPublic()) }

// Marshal serializes the private keys for the secret store:
// "VD" | version | HPKE private key (32) | Ed25519 seed (32).
func (d *DeviceKeys) Marshal() ([]byte, error) {
	enc, err := d.Enc.Bytes()
	if err != nil {
		return nil, err
	}
	if len(enc) != 32 {
		return nil, fmt.Errorf("unexpected HPKE private key size %d", len(enc))
	}
	out := []byte{'V', 'D', 1}
	out = append(out, enc...)
	return append(out, d.Sign.Seed()...), nil
}

// UnmarshalDeviceKeys reverses Marshal.
func UnmarshalDeviceKeys(b []byte) (*DeviceKeys, error) {
	if len(b) != 3+32+32 || b[0] != 'V' || b[1] != 'D' || b[2] != 1 {
		return nil, errors.New("not VetroLog device keys")
	}
	enc, err := kem().NewPrivateKey(b[3:35])
	if err != nil {
		return nil, err
	}
	return &DeviceKeys{Enc: enc, Sign: ed25519.NewKeyFromSeed(b[35:67])}, nil
}

// Fingerprint of a device's public keys: 60 bits of a hash, as three groups
// of six digits. Must match the server's protocol.DeviceFingerprint (both
// are tested against the same vector).
func Fingerprint(encPublicKey, signPublicKey []byte) string {
	h := sha256.New()
	h.Write([]byte("vetrolog-device-fingerprint-v1"))
	h.Write(encPublicKey)
	h.Write(signPublicKey)
	sum := h.Sum(nil)
	n := binary.BigEndian.Uint64(sum[:8]) >> 4
	d := fmt.Sprintf("%018d", n%1_000_000_000_000_000_000)
	return d[0:6] + " " + d[6:12] + " " + d[12:18]
}
