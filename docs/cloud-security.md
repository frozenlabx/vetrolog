# VetroLog Cloud: security design

VetroLog Cloud syncs and backs up a user's connection catalog, saved queries
and settings across their devices. It is **end-to-end encrypted**: data is
encrypted on the user's devices, and the server stores only ciphertext. This
document describes the design so it can be reviewed in public. Please report
problems as described in [SECURITY.md](../SECURITY.md).

Code: client-side crypto in [`internal/cloud/crypto`](../internal/cloud/crypto),
server in [`cloud/`](../cloud). The server module never imports the client
crypto (enforced in CI).

## Goals

- A breach of the server or database (Neon Postgres) reveals **no** connection
  details, passwords, queries or settings.
- A stolen Google account alone gives **no** access to data: a new device
  needs approval from an existing device, or the recovery key.
- A stolen refresh token is useless without the device's private key.
- The server cannot swap in keys it controls or silently roll data back
  without devices noticing.

**Out of scope:** a compromised device (malware on a signed-in machine sees
what the user sees); traffic analysis beyond the metadata listed below.

## What the server sees

Account email, name and avatar (from Google); device names, platforms and
public keys; item ids, types, sizes padded to 256 bytes, timestamps, which
device wrote each change, and key versions. Never plaintext item contents.

## Primitives

| Use | Algorithm |
|---|---|
| Item encryption | XChaCha20-Poly1305 (random 192-bit nonce) |
| Key wrapping | HPKE (RFC 9180) base mode: KEM ML-KEM-768 + X25519 (hybrid, post-quantum), KDF HKDF-SHA256, AEAD ChaCha20-Poly1305 |
| Signatures | Ed25519 |
| Derivation | HKDF-SHA256 |
| API access tokens | Ed25519 JWT, 1 hour |

Go standard library (`crypto/hpke`, `crypto/ed25519`, `crypto/hkdf`) and
`golang.org/x/crypto/chacha20poly1305`. No custom primitives.

## Keys

- **Vault key**: 32 random bytes per *key version*. It encrypts a vault's
  items. Each user has a personal vault; team vaults come later.
- **Device keys** are made on the device and never leave it: an HPKE key pair
  (vault keys are wrapped to it) and an Ed25519 key pair (signs grants and
  refresh requests).
- **Recovery key**: 32 random bytes shown once as `VLRK-` + 55 Crockford
  base32 characters, with a 16-bit checksum to catch typos. Through
  HKDF-SHA256 (salt `vetrolog.recovery.v1`) it derives an HPKE key pair (`kem`
  label; vault keys are also wrapped to it) and an Ed25519 key pair (`auth`
  label; it answers server challenges). The server stores only the public
  halves.
- **Device fingerprint**: 60 bits of SHA-256 over the device's public keys,
  shown as three groups of six digits. Users compare it on both screens
  before approving a device.

## Formats

All formats start with a magic, a version and an algorithm id. A golden test
for each format fails if it changes.

- **Item envelope**: `"VL" | 1 | alg=1 | key_version (u32) | nonce (24) |
  ciphertext`. The AEAD associated data is
  `"vetrolog.item.v1"`, then the header, vault id, item id and item type, each
  length-prefixed. An envelope moved to another item, vault or type, or
  relabeled with another key version, fails to decrypt. The plaintext is
  length-prefixed and zero-padded to a multiple of 256 bytes, and padding is
  checked on decrypt.
- **Wrapped vault key**: `"VW" | 1 | alg=1 | HPKE enc ‖ ciphertext`. The HPKE
  `info` is `"vetrolog.wrap.v1"`, then the vault id, key version, grantee type
  (device, user or recovery) and grantee id, each length-prefixed. A wrapped key
  handed to another recipient or relabeled fails to unwrap.
- **Grant signature**: Ed25519 by the device that did the wrapping, over
  `"vetrolog.grant.v1"`, the vault, key version, grantee type and grantee id,
  and SHA-256 of the wrapped key. Before a device uses a wrapped key, it
  checks that one of the user's known devices signed it. So the server cannot
  substitute a key it made.

## Flows

**First device.**
1. It makes the vault key, account keys and recovery key.
2. It uploads the vault key wrapped to itself and to the recovery key.
3. It shows the recovery key once. The user must re-type parts of it, and
   sync stays off until then.

**New device.**
1. It signs in and registers as `pending`.
2. An existing device shows the request with both fingerprints, and the user
   compares them.
3. The existing device wraps the vault key to the new device and signs the
   grant.

Server-side device status is advisory: a device has access only through a
grant. Before using a grant, a device checks its signature against the
granting device's key, and pins every device's key fingerprint the first
time it sees it (trust on first use; a pending device is pinned only when the
user approves it after comparing codes). If the server later reports
different keys for a known device, its grants are ignored and the UI flags it.
The approving device also re-checks the code the user compared against the
keys it is about to wrap to, so a key swapped in between is refused.

Once an account has encryption set up, a new device is never trusted
automatically, even if every other device has signed out: it needs another
device's approval or the recovery key. A stolen Google account alone gets
nothing.

**Signing out** removes the device for good: the server revokes it and
deletes the keys wrapped to it, and the app deletes its device keys. Signing
in again makes a new device that must be approved.

**Recovery** (all devices lost).
1. The user types the recovery key.
2. The device unwraps the recovery grant and signs a fresh server challenge
   with the recovery auth key.
3. It grants itself access, then prompts the user to rotate the recovery key.
4. Once active, it can see the account's devices, and checks that the
   recovery grants it used were signed by one of them. If not (the server
   planted a key), it discards the keys and says so.

**Revoking a device.**
1. The device's grants and sessions are deleted.
2. A new vault key version is made and wrapped to the remaining devices and
   the recovery key. Old versions are kept, wrapped under the new one, so
   history stays readable.
3. Items are re-encrypted in batches. During the rotation the server rejects
   writes made with an old key version.
4. The UI reminds the user to change the database passwords that device
   could see.

**Your data, your call.** An approved device can download everything the
server stores about the account (device list, encrypted items, the account's
audit log) and can delete the account. Deleting needs the account's email
address typed in, and removes the account, its devices, keys, items and
history at once; the audit log keeps that it happened, by id only. A device
that is only signed in (say, with a stolen Google account) can do neither.
Local data stays on each device.

**Ordering and rollback.** Every change carries a hybrid logical clock
timestamp inside its ciphertext. Devices refuse a "new" version older than
one they already hold (rollback by the server), and refuse timestamps more
than 24 hours in the future.

## Sync

**What syncs.** Saved connections (with their passwords and SSH
passphrases), saved queries, the theme, and each device's open editor tabs
("continue from another device"). **What stays on the device:** SQLite
connections, file paths that only make sense on one machine (SQLite files,
SSH key files, certificate files), and AI settings, which hold API keys.

**How.** Each record is one item, sealed as above. Its plaintext carries the
record kind, its local id and a clock timestamp; the item id is the local id
(or derived from it), and a device refuses an item whose content names a
different record. The server orders writes per vault with a gap-free
sequence and rejects a write whose base revision is stale; the device then
pulls, merges and retries. Writes are idempotent, so a retried batch is
never applied twice.

**Merging.** A three-way merge per field, against the last version both
sides agreed on (kept locally, encrypted under the local data key). When
both devices change the same field, the newer change wins, except a saved
query's SQL: then both versions are kept and the user is told. A change made
on the device while a sync is running is never overwritten: remote changes
are applied with compare-and-set.

**History.** The server keeps earlier versions of each item (the free
instance: 10 versions or 14 days) and deleted items for 90 days. A device
can restore one item's earlier version, or everything as it was at a moment;
restoring writes new versions, so it can be undone the same way.

**Quiet by design.** One process per computer syncs. Idle checks are
answered from the server's memory, and open tabs upload at most every five
minutes, so an idle account costs the server nothing.

## Sessions

Sign-in uses Google OpenID Connect with PKCE and a server-issued, single-use
nonce bound into the ID token. The server checks the audience against an
allowlist, along with the issuer, expiry and `email_verified`. It then issues:
- **Access tokens:** 1 hour, Ed25519 JWT. (Longer than usual so an idle
  account doesn't wake the database; a revoked device is cut off within the
  server's device-status cache, at most an hour, and loses the vault keys
  immediately on rotation.)
- **Refresh tokens:** 256-bit random, stored as HMAC-SHA256 under a server
  secret, and rotated on every use. Every refresh must be **signed by the
  device's Ed25519 key**, with a timestamp within 5 minutes. Presenting a spent
  token again revokes the whole session, except within 30 seconds, which
  allows for the desktop app and VS Code racing on the same machine.

**Sign-in with a code** (VS Code Remote, machines without a browser) runs
Google's device flow on the server. The app sends its device public keys and
gets a code and a secret handle. The user enters the code at google.com/device.
The app polls the server with the handle, and the server polls Google, which
returns the ID token to the server directly over TLS. The token never passes
through the app, so it needs no nonce. A handle is spent on success,
cancellation or expiry. A device signed in this way follows the same rules
(approval, recovery key) as one signed in through the browser.

## Limits we state plainly

- **Lose every device and the recovery key, and the data is gone.** No one,
  including VetroLog, can recover it. The app makes the user confirm the
  recovery key and offers a printable emergency kit.
- **Revocation cannot reach the past.** A revoked device may have copied what
  it could already read. Rotating database credentials at the source is the
  real fix, and the app prompts for it.
- **The key directory comes from the server.** Pinning catches a device whose
  keys change, and grant signatures catch planted keys, but a device seen for
  the first time is trusted on first use. Comparing security codes when
  approving is what protects a new device.
- **Team "use without seeing"** (planned) hides values in the UI only. Anyone
  who can connect can, in principle, extract the password.

## Testing

- Golden vectors for every format.
- Flipping each byte of an envelope must be detected; so must flipped bytes
  sampled across a wrapped key.
- Every binding is tested: other vault, item, type, key version or recipient.
- Fuzzing: opening envelopes, unwrapping keys and parsing recovery keys.
- Clock properties under random interleavings.
- On the server, tests against Postgres with a fake OpenID provider cover
  nonce replay, token audience and issuer, refresh signatures, token reuse,
  and the database role's privileges.
- Sync is tested end to end with two and three devices, each with its own
  local database, against the real API: merging, conflict copies, deletes,
  device-local paths, no plaintext on the server, rollback and identity
  refusal, key rotation after a revoke (a device added later reads old data
  through the key chain), history, point-in-time restore, and open tabs.
- The app's cloud client is tested end to end against the real API and
  Postgres: setup, approval with a wrong and a right code, recovery with a
  wrong and a right key, rotation, revocation, sign-out, and two processes
  refreshing one session at once. A fake malicious server checks that forged
  grants, swapped device keys and grants from pending devices are refused.
