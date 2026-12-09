// Package audit appends to the hash-chained audit log (app.audit_events).
// Each event's hash covers the previous one, so deleting or editing a row
// breaks the chain; the API's database role cannot update or delete rows.
package audit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"time"

	"github.com/jackc/pgx/v5"
)

// lockKey serializes appends (transaction-scoped: works through Neon's pooler).
const lockKey = 7_461_234_909

// Event is one audited action.
type Event struct {
	UserID   string // may be ""
	DeviceID string // may be ""
	Action   string // e.g. "user.signed_in"
	Target   string // e.g. a device id
}

// Append adds ev inside tx (it commits or rolls back with the change it audits).
func Append(ctx context.Context, tx pgx.Tx, ev Event) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", lockKey); err != nil {
		return err
	}
	prev := make([]byte, sha256.Size)
	err := tx.QueryRow(ctx, "SELECT hash FROM app.audit_events ORDER BY id DESC LIMIT 1").Scan(&prev)
	if err != nil && err != pgx.ErrNoRows {
		return err
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	_, err = tx.Exec(ctx, `INSERT INTO app.audit_events(at, user_id, device_id, action, target, prev_hash, hash)
		VALUES ($1, NULLIF($2, '')::uuid, NULLIF($3, '')::uuid, $4, $5, $6, $7)`,
		at, ev.UserID, ev.DeviceID, ev.Action, ev.Target, prev, Hash(prev, at, ev))
	return err
}

// Hash is an event's chain hash: sha256 over the previous hash and the
// event's fields, each length-prefixed.
func Hash(prev []byte, at time.Time, ev Event) []byte {
	h := sha256.New()
	field := func(b []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	field(prev)
	field([]byte(at.UTC().Format(time.RFC3339Nano)))
	field([]byte(ev.UserID))
	field([]byte(ev.DeviceID))
	field([]byte(ev.Action))
	field([]byte(ev.Target))
	return h.Sum(nil)
}
