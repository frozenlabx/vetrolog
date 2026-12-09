package protocol

import "testing"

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
