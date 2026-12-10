package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

const grantStatementVector = "31919f5dfe81910317f4285b6ee589468433fa81edb84b369292c3b38b50aa4a"

// The same vector is in the app (internal/cloud/crypto/testdata/
// fingerprint_v1.txt): client and server must compute identical
// fingerprints, or users could not compare them.
func TestDeviceFingerprintVector(t *testing.T) {
	enc := make([]byte, EncPublicKeySize)
	for i := range enc {
		enc[i] = byte(i)
	}
	sign := make([]byte, SignPublicKeySize)
	for i := range sign {
		sign[i] = byte(255 - i)
	}
	if got, want := DeviceFingerprint(enc, sign), "085066 088186 127243"; got != want {
		t.Fatalf("fingerprint = %q, want %q", got, want)
	}
}

// The same vector is in the app's crypto tests (TestGrantStatementVector).
func TestGrantStatementVector(t *testing.T) {
	g := WrappedGrant{VaultID: "vault-1", KeyVersion: 7, GranteeType: GranteeDevice, GranteeID: "device-9", WrappedKey: []byte("wrapped")}
	sum := sha256.Sum256(GrantStatement(g))
	if got, want := hex.EncodeToString(sum[:]), grantStatementVector; got != want {
		t.Fatalf("grant statement hash = %s, want %s", got, want)
	}
}
