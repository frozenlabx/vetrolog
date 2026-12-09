package crypto

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"strings"
)

// RecoveryKey is the 32-byte secret the user writes down. With it, any new
// device can get the vault keys back after all devices are lost. VetroLog
// cannot recover it: losing it and every device means losing the data.
type RecoveryKey struct{ secret [32]byte }

// Recovery key text: "VLRK-" and 55 Crockford base32 characters in groups of
// five (32 bytes of key + 2 bytes of checksum). Parsing ignores case, spaces
// and dashes, and reads O as 0 and I/L as 1.
const (
	recoveryPrefix   = "VLRK"
	recoveryAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	recoveryChars    = 55 // ceil(34*8/5)
)

// ErrRecoveryKeyTypo means the text is not a valid recovery key, most
// likely a mistyped character.
var ErrRecoveryKeyTypo = errors.New("this recovery key has a typo: please check each character")

// NewRecoveryKey makes a random recovery key.
func NewRecoveryKey() (*RecoveryKey, error) {
	var rk RecoveryKey
	_, err := rand.Read(rk.secret[:])
	return &rk, err
}

func recoveryChecksum(secret []byte) []byte {
	sum := sha256.Sum256(append([]byte("vetrolog.recovery.check.v1"), secret...))
	return sum[:2]
}

// String is the text the user writes down.
func (rk *RecoveryKey) String() string {
	data := append(append([]byte{}, rk.secret[:]...), recoveryChecksum(rk.secret[:])...)
	var sb strings.Builder
	sb.WriteString(recoveryPrefix)
	var acc uint32
	bits := 0
	n := 0
	emit := func(v uint32) {
		if n%5 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(recoveryAlphabet[v&31])
		n++
	}
	for _, b := range data {
		acc = acc<<8 | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			emit(acc >> bits)
		}
	}
	if bits > 0 {
		emit(acc << (5 - bits))
	}
	return sb.String()
}

// ParseRecoveryKey reads a recovery key the user typed.
func ParseRecoveryKey(s string) (*RecoveryKey, error) {
	s = strings.ToUpper(s)
	s = strings.NewReplacer("-", "", " ", "", "\t", "", "\n", "", "\r", "").Replace(s)
	s = strings.TrimPrefix(s, recoveryPrefix)
	if len(s) != recoveryChars {
		return nil, ErrRecoveryKeyTypo
	}
	var acc uint32
	bits := 0
	data := make([]byte, 0, 34)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case 'O':
			c = '0'
		case 'I', 'L':
			c = '1'
		}
		v := strings.IndexByte(recoveryAlphabet, c)
		if v < 0 {
			return nil, ErrRecoveryKeyTypo
		}
		acc = acc<<5 | uint32(v)
		bits += 5
		if bits >= 8 {
			bits -= 8
			data = append(data, byte(acc>>bits))
		}
	}
	if acc&(1<<bits-1) != 0 || len(data) != 34 { // leftover bits must be zero
		return nil, ErrRecoveryKeyTypo
	}
	if subtle.ConstantTimeCompare(recoveryChecksum(data[:32]), data[32:]) != 1 {
		return nil, ErrRecoveryKeyTypo
	}
	var rk RecoveryKey
	copy(rk.secret[:], data[:32])
	return &rk, nil
}

func (rk *RecoveryKey) derive(label string, n int) []byte {
	out, err := hkdf.Key(sha256.New, rk.secret[:], []byte("vetrolog.recovery.v1"), label, n)
	if err != nil {
		panic(err) // only for invalid lengths, which are constants here
	}
	return out
}

// EncKey is the HPKE key pair vault keys are also wrapped to.
func (rk *RecoveryKey) EncKey() (hpke.PrivateKey, error) {
	return kem().DeriveKeyPair(rk.derive("kem", 64))
}

// AuthKey proves to the server that the caller knows the recovery key.
func (rk *RecoveryKey) AuthKey() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(rk.derive("auth", ed25519.SeedSize))
}
