package crypto

import (
	"crypto/ed25519"
	"crypto/sha256"
)

// Grants are signed by the device that wrapped the key, so the server (or
// anyone who breaks into it) cannot hand a device a key it did not get from
// one of the user's own devices.
func grantStatement(g Grant, wrapped []byte) []byte {
	sum := sha256.Sum256(wrapped)
	return lp([]byte("vetrolog.grant.v1"), []byte(g.VaultID), u32(g.KeyVersion), []byte(g.GranteeType), []byte(g.GranteeID), sum[:])
}

// SignGrant signs that the granting device wrapped this key for g.
func SignGrant(signer ed25519.PrivateKey, g Grant, wrapped []byte) []byte {
	return ed25519.Sign(signer, grantStatement(g, wrapped))
}

// VerifyGrant checks a grant signature against a device's public key.
func VerifyGrant(pub ed25519.PublicKey, g Grant, wrapped, sig []byte) bool {
	return len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, grantStatement(g, wrapped), sig)
}

// SignRecoveryChallenge answers the server's recovery challenge.
func SignRecoveryChallenge(auth ed25519.PrivateKey, challenge []byte) []byte {
	return ed25519.Sign(auth, lp([]byte("vetrolog.recovery.challenge.v1"), challenge))
}

// VerifyRecoveryChallenge is the server-side check (here for tests and
// documentation; the server has its own copy that cannot decrypt anything).
func VerifyRecoveryChallenge(pub ed25519.PublicKey, challenge, sig []byte) bool {
	return len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, lp([]byte("vetrolog.recovery.challenge.v1"), challenge), sig)
}
