package crypto

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata/")

// golden compares got with testdata/name, or writes it with -update.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update once to create it)", err)
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Fatalf("%s changed: this breaks data already encrypted by users.\ngot:  %s\nwant: %s", name, got, want)
	}
}

func fixedVaultKey(t *testing.T) VaultKey {
	t.Helper()
	vk, err := VaultKeyFromBytes(3, bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return vk
}

var ref = ItemRef{VaultID: "0190a0a0-0000-7000-8000-000000000001", ItemID: "0190a0a0-0000-7000-8000-0000000000aa", ItemType: "connection"}

func TestEnvelopeRoundTripAndPadding(t *testing.T) {
	vk, _ := NewVaultKey(1)
	for _, n := range []int{0, 1, 251, 252, 253, 1000, 70_000} {
		pt := bytes.Repeat([]byte{'x'}, n)
		env, err := SealItem(vk, ref, pt)
		if err != nil {
			t.Fatal(err)
		}
		if body := len(env) - envelopeHeaderLen - 16; body%PadBlock != 0 {
			t.Errorf("%d bytes: padded body %d not a multiple of %d", n, body, PadBlock)
		}
		got, err := OpenItem(vk, ref, env)
		if err != nil || !bytes.Equal(got, pt) {
			t.Fatalf("%d bytes: round trip failed: %v", n, err)
		}
	}
	a, _ := SealItem(vk, ref, []byte("same"))
	b, _ := SealItem(vk, ref, []byte("same"))
	if bytes.Equal(a, b) {
		t.Fatal("two encryptions of the same plaintext are identical (nonce reuse)")
	}
	if _, err := SealItem(vk, ref, make([]byte, MaxItemPlaintext+1)); err == nil {
		t.Fatal("oversized item sealed")
	}
}

func TestEnvelopeEveryByteIsAuthenticated(t *testing.T) {
	vk, _ := NewVaultKey(7)
	env, _ := SealItem(vk, ref, []byte(`{"host":"db.internal","password":"hunter2"}`))
	for i := range env {
		bad := bytes.Clone(env)
		bad[i] ^= 0x01
		if _, err := OpenItem(vk, ref, bad); err == nil {
			t.Fatalf("flipping byte %d was not detected", i)
		}
	}
	if _, err := OpenItem(vk, ref, env[:len(env)-1]); err == nil {
		t.Fatal("truncated envelope opened")
	}
	if _, err := OpenItem(vk, ref, append(bytes.Clone(env), 0)); err == nil {
		t.Fatal("extended envelope opened")
	}
}

func TestEnvelopeIsBoundToItsPlace(t *testing.T) {
	vk, _ := NewVaultKey(2)
	env, _ := SealItem(vk, ref, []byte("secret"))
	for name, other := range map[string]ItemRef{
		"vault": {VaultID: "other-vault", ItemID: ref.ItemID, ItemType: ref.ItemType},
		"item":  {VaultID: ref.VaultID, ItemID: "other-item", ItemType: ref.ItemType},
		"type":  {VaultID: ref.VaultID, ItemID: ref.ItemID, ItemType: "saved_query"},
		// Field boundaries are unambiguous.
		"shifted": {VaultID: ref.VaultID + ref.ItemID[:1], ItemID: ref.ItemID[1:], ItemType: ref.ItemType},
	} {
		if _, err := OpenItem(vk, other, env); !errors.Is(err, ErrDecrypt) {
			t.Errorf("moved to another %s: %v", name, err)
		}
	}
	other, _ := NewVaultKey(2)
	if _, err := OpenItem(other, ref, env); err == nil {
		t.Error("opened with another key")
	}
	newer := vk
	newer.Version = 3
	if _, err := OpenItem(newer, ref, env); err == nil {
		t.Error("opened with a key labelled with another version")
	}
	if v, err := EnvelopeKeyVersion(env); err != nil || v != 2 {
		t.Errorf("EnvelopeKeyVersion = %d, %v", v, err)
	}
}

func TestEnvelopeGolden(t *testing.T) {
	env, err := sealItem(fixedVaultKey(t), ref, []byte(`{"name":"prod"}`), bytes.Repeat([]byte{0x07}, 24))
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "envelope_v1.hex", []byte(hex.EncodeToString(env)))
	got, err := OpenItem(fixedVaultKey(t), ref, env)
	if err != nil || string(got) != `{"name":"prod"}` {
		t.Fatalf("golden envelope does not open: %v", err)
	}
}

func TestWrapUnwrap(t *testing.T) {
	dev, err := NewDeviceKeys()
	if err != nil {
		t.Fatal(err)
	}
	vk, _ := NewVaultKey(4)
	g := Grant{VaultID: ref.VaultID, KeyVersion: 4, GranteeType: GranteeDevice, GranteeID: "device-1"}
	w, err := WrapVaultKey(dev.EncPublic(), vk, g)
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnwrapVaultKey(dev.Enc, w, g)
	if err != nil || got != vk {
		t.Fatalf("unwrap: %v", err)
	}
	for name, other := range map[string]Grant{
		"vault":   {VaultID: "x", KeyVersion: 4, GranteeType: GranteeDevice, GranteeID: "device-1"},
		"version": {VaultID: ref.VaultID, KeyVersion: 5, GranteeType: GranteeDevice, GranteeID: "device-1"},
		"type":    {VaultID: ref.VaultID, KeyVersion: 4, GranteeType: GranteeUser, GranteeID: "device-1"},
		"grantee": {VaultID: ref.VaultID, KeyVersion: 4, GranteeType: GranteeDevice, GranteeID: "device-2"},
	} {
		if _, err := UnwrapVaultKey(dev.Enc, w, other); err == nil {
			t.Errorf("unwrapped under another %s", name)
		}
	}
	someoneElse, _ := NewDeviceKeys()
	if _, err := UnwrapVaultKey(someoneElse.Enc, w, g); err == nil {
		t.Error("unwrapped by another device")
	}
	for i := 0; i < len(w); i += 7 {
		bad := bytes.Clone(w)
		bad[i] ^= 0x80
		if _, err := UnwrapVaultKey(dev.Enc, bad, g); err == nil {
			t.Fatalf("flipping byte %d of a wrapped key was not detected", i)
		}
	}
	if _, err := WrapVaultKey(dev.EncPublic(), vk, Grant{KeyVersion: 9}); err == nil {
		t.Error("wrapped under a grant for another key version")
	}
	if _, err := WrapVaultKey([]byte("short"), vk, g); err == nil {
		t.Error("wrapped to an invalid public key")
	}
}

func TestDeviceKeysPersist(t *testing.T) {
	dev, _ := NewDeviceKeys()
	if len(dev.EncPublic()) != EncPublicKeySize {
		t.Fatalf("enc public key %d bytes, server expects %d", len(dev.EncPublic()), EncPublicKeySize)
	}
	b, err := dev.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnmarshalDeviceKeys(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back.EncPublic(), dev.EncPublic()) || !back.SignPublic().Equal(dev.SignPublic()) || back.Fingerprint() != dev.Fingerprint() {
		t.Fatal("device keys changed after a save and load")
	}
	vk, _ := NewVaultKey(1)
	g := Grant{VaultID: "v", KeyVersion: 1, GranteeType: GranteeDevice, GranteeID: "d"}
	w, _ := WrapVaultKey(dev.EncPublic(), vk, g)
	if got, err := UnwrapVaultKey(back.Enc, w, g); err != nil || got != vk {
		t.Fatal("reloaded keys cannot unwrap")
	}
	if _, err := UnmarshalDeviceKeys(b[:10]); err == nil {
		t.Fatal("truncated keys accepted")
	}
}

// The same vector is in cloud/protocol: client and server must agree.
func TestFingerprintVector(t *testing.T) {
	enc := make([]byte, EncPublicKeySize)
	for i := range enc {
		enc[i] = byte(i)
	}
	sign := make([]byte, 32)
	for i := range sign {
		sign[i] = byte(255 - i)
	}
	golden(t, "fingerprint_v1.txt", []byte(Fingerprint(enc, sign)))
}

func TestRecoveryKeyText(t *testing.T) {
	rk, err := NewRecoveryKey()
	if err != nil {
		t.Fatal(err)
	}
	s := rk.String()
	if !strings.HasPrefix(s, "VLRK-") || len(strings.Split(s, "-")) != 12 {
		t.Fatalf("format: %s", s)
	}
	for _, typed := range []string{
		s,
		strings.ToLower(s),
		strings.ReplaceAll(s, "-", " "),
		strings.TrimPrefix(s, "VLRK-"),
		strings.NewReplacer("0", "O", "1", "I").Replace(s),
		strings.NewReplacer("1", "l").Replace(s),
	} {
		back, err := ParseRecoveryKey(typed)
		if err != nil || back.secret != rk.secret {
			t.Fatalf("could not read %q: %v", typed, err)
		}
	}
}

func TestRecoveryKeyCatchesTypos(t *testing.T) {
	var rk RecoveryKey
	for i := range rk.secret {
		rk.secret[i] = byte(i * 7)
	}
	body := strings.ReplaceAll(strings.TrimPrefix(rk.String(), "VLRK-"), "-", "")
	missed := 0
	for i := 0; i < len(body); i++ {
		for _, c := range recoveryAlphabet {
			if byte(c) == body[i] {
				continue
			}
			typo := body[:i] + string(c) + body[i+1:]
			if back, err := ParseRecoveryKey(typo); err == nil && back.secret != rk.secret {
				missed++
			}
		}
	}
	// A 16-bit checksum misses about 1 in 65,536 random typos.
	if missed > 1 {
		t.Fatalf("%d single-character typos were accepted", missed)
	}
	for _, bad := range []string{"", "VLRK-", "VLRK-AAAAA", strings.Repeat("U", 55), body[:54], body + "0"} {
		if _, err := ParseRecoveryKey(bad); !errors.Is(err, ErrRecoveryKeyTypo) {
			t.Errorf("ParseRecoveryKey(%q) = %v", bad, err)
		}
	}
}

func TestRecoveryKeyGoldenAndUse(t *testing.T) {
	var rk RecoveryKey
	for i := range rk.secret {
		rk.secret[i] = byte(i)
	}
	enc, err := rk.EncKey()
	if err != nil {
		t.Fatal(err)
	}
	encSum := sha256.Sum256(enc.PublicKey().Bytes())
	out, _ := json.MarshalIndent(map[string]string{
		"text":                rk.String(),
		"enc_public_sha256":   hex.EncodeToString(encSum[:]),
		"auth_public_key_hex": hex.EncodeToString(rk.AuthKey().Public().(ed25519.PublicKey)),
	}, "", "  ")
	golden(t, "recovery_v1.json", out)

	// Wrap to the recovery key, recover from the written-down text.
	vk, _ := NewVaultKey(1)
	g := Grant{VaultID: "v", KeyVersion: 1, GranteeType: GranteeRecovery, GranteeID: "user-1"}
	w, err := WrapVaultKey(enc.PublicKey().Bytes(), vk, g)
	if err != nil {
		t.Fatal(err)
	}
	typed, _ := ParseRecoveryKey(strings.ToLower(rk.String()))
	encAgain, _ := typed.EncKey()
	if got, err := UnwrapVaultKey(encAgain, w, g); err != nil || got != vk {
		t.Fatalf("recovery unwrap: %v", err)
	}

	ch := []byte("server-challenge")
	sig := SignRecoveryChallenge(typed.AuthKey(), ch)
	if !VerifyRecoveryChallenge(rk.AuthKey().Public().(ed25519.PublicKey), ch, sig) {
		t.Fatal("recovery challenge failed")
	}
	if VerifyRecoveryChallenge(rk.AuthKey().Public().(ed25519.PublicKey), []byte("other"), sig) {
		t.Fatal("signature valid for another challenge")
	}
}

func TestGrantSignatures(t *testing.T) {
	dev, _ := NewDeviceKeys()
	g := Grant{VaultID: "v", KeyVersion: 2, GranteeType: GranteeDevice, GranteeID: "new-device"}
	wrapped := []byte("wrapped-key-bytes")
	sig := SignGrant(dev.Sign, g, wrapped)
	if !VerifyGrant(dev.SignPublic(), g, wrapped, sig) {
		t.Fatal("valid grant rejected")
	}
	if VerifyGrant(dev.SignPublic(), g, []byte("swapped-key"), sig) {
		t.Fatal("grant valid for a different wrapped key (server swapped it)")
	}
	g2 := g
	g2.GranteeID = "attacker-device"
	if VerifyGrant(dev.SignPublic(), g2, wrapped, sig) {
		t.Fatal("grant valid for another device")
	}
	other, _ := NewDeviceKeys()
	if VerifyGrant(other.SignPublic(), g, wrapped, sig) {
		t.Fatal("grant valid under another device's key")
	}
}

func TestHLC(t *testing.T) {
	wall := time.UnixMilli(1_000_000)
	c := NewClock("dev-a", HLC{})
	c.now = func() time.Time { return wall }
	a := c.Now()
	b := c.Now() // same millisecond
	if b.Compare(a) <= 0 {
		t.Fatalf("not increasing: %+v then %+v", a, b)
	}
	// A remote change from a device whose clock is ahead.
	remote := HLC{Wall: wall.UnixMilli() + 5000, Counter: 3, Node: "dev-b"}
	if err := c.Observe(remote); err != nil {
		t.Fatal(err)
	}
	if next := c.Now(); next.Compare(remote) <= 0 {
		t.Fatalf("after observing %+v, Now() = %+v", remote, next)
	}
	if err := c.Observe(HLC{Wall: wall.Add(48 * time.Hour).UnixMilli(), Node: "bad"}); !errors.Is(err, ErrClockSkew) {
		t.Fatalf("far-future timestamp: %v", err)
	}

	// Random interleavings: every issued timestamp is greater than all
	// timestamps issued or observed before it.
	r := rand.New(rand.NewPCG(1, 2))
	c = NewClock("dev-a", HLC{})
	ms := int64(1_000_000)
	c.now = func() time.Time { return time.UnixMilli(ms) }
	var highest HLC
	for i := 0; i < 5000; i++ {
		ms += int64(r.IntN(3)) - 1 // clock may even step back
		if r.IntN(2) == 0 {
			rem := HLC{Wall: ms + int64(r.IntN(2000)) - 1000, Counter: uint32(r.IntN(5)), Node: "dev-b"}
			if err := c.Observe(rem); err != nil {
				t.Fatal(err)
			}
			if rem.Compare(highest) > 0 {
				highest = rem
			}
			continue
		}
		ts := c.Now()
		if ts.Compare(highest) <= 0 {
			t.Fatalf("step %d: %+v not after %+v", i, ts, highest)
		}
		highest = ts
	}
}

// The server checks grant signatures with its own copy of the statement
// format (cloud/protocol.GrantStatement); both are pinned to this vector.
func TestGrantStatementVector(t *testing.T) {
	g := Grant{VaultID: "vault-1", KeyVersion: 7, GranteeType: GranteeDevice, GranteeID: "device-9"}
	sum := sha256.Sum256(grantStatement(g, []byte("wrapped")))
	if got := hex.EncodeToString(sum[:]); got != "31919f5dfe81910317f4285b6ee589468433fa81edb84b369292c3b38b50aa4a" {
		t.Fatalf("grant statement changed: %s (the server would reject every grant)", got)
	}
}
