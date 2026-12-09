package crypto

import (
	"bytes"
	"testing"
)

// Fuzz setup runs again in every worker process, so seeds use fixed keys
// and the checks only require that anything accepted is genuine.

func FuzzOpenItem(f *testing.F) {
	vk, _ := VaultKeyFromBytes(1, bytes.Repeat([]byte{1}, 32))
	env, _ := sealItem(vk, ref, []byte("seed"), bytes.Repeat([]byte{9}, 24))
	f.Add(env)
	f.Add([]byte("VL"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = EnvelopeKeyVersion(data)
		if pt, err := OpenItem(vk, ref, data); err == nil && string(pt) != "seed" {
			t.Fatalf("forged envelope opened: %q", pt)
		}
	})
}

func FuzzParseRecoveryKey(f *testing.F) {
	var rk RecoveryKey
	f.Add(rk.String())
	f.Add("VLRK-")
	f.Fuzz(func(t *testing.T, s string) {
		k, err := ParseRecoveryKey(s)
		if err != nil {
			return
		}
		// Anything accepted must round-trip.
		back, err := ParseRecoveryKey(k.String())
		if err != nil || back.secret != k.secret {
			t.Fatalf("accepted %q but it does not round-trip", s)
		}
	})
}

func FuzzUnwrap(f *testing.F) {
	dev, err := UnmarshalDeviceKeys(append([]byte{'V', 'D', 1}, bytes.Repeat([]byte{3}, 64)...))
	if err != nil {
		f.Fatal(err)
	}
	vk, _ := VaultKeyFromBytes(1, bytes.Repeat([]byte{5}, 32))
	g := Grant{VaultID: "v", KeyVersion: 1, GranteeType: GranteeDevice, GranteeID: "d"}
	w, _ := WrapVaultKey(dev.EncPublic(), vk, g)
	f.Add(w)
	f.Fuzz(func(t *testing.T, data []byte) {
		if got, err := UnwrapVaultKey(dev.Enc, data, g); err == nil && got != vk {
			t.Fatal("forged wrapped key accepted")
		}
	})
}
