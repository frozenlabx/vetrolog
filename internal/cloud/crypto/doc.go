// Package crypto is VetroLog Cloud's end-to-end encryption. All encryption
// and decryption of synced data happens here, on the user's devices; the
// server only ever stores what this package produces.
//
// Keys:
//   - Vault key (32 random bytes per key version) encrypts items.
//   - Device keys, made on each device: an HPKE key pair (ML-KEM-768 +
//     X25519, post-quantum hybrid) that vault keys are wrapped to, and an
//     Ed25519 key pair that signs grants and refresh requests.
//   - Recovery key: 32 random bytes the user writes down. It derives an HPKE
//     key pair (vault keys are also wrapped to it) and an Ed25519 key pair
//     (proves knowledge of it to the server).
//
// Formats start with a two-letter magic, a format version and an algorithm
// id, so they can evolve. Everything a value is bound to (vault, item, type,
// key version, recipient) goes into the AEAD's associated data or the HPKE
// info, so a ciphertext moved elsewhere fails to decrypt.
//
// Changing any format or derivation breaks existing data: the golden tests
// in testdata/ exist to catch that.
package crypto
