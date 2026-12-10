package crypto

import (
	"encoding/binary"
	"errors"
)

// ErrDecrypt is returned for anything that fails to authenticate or parse.
// Callers must not try to distinguish causes (that helps attackers).
var ErrDecrypt = errors.New("cannot decrypt: data is damaged or belongs elsewhere")

// lp appends length-prefixed fields to b (unambiguous concatenation).
func lp(b []byte, fields ...[]byte) []byte {
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

func u32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
