// Package account lets users take their data with them and delete their
// account.
package account

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/audit"
	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/protocol"
)

var (
	errNotApproved = auth.Fail(http.StatusForbidden, protocol.CodeDeviceNotApproved,
		"Only an approved device can do this. Approve this device from another one first.")
	errConfirm = auth.Fail(http.StatusBadRequest, protocol.CodeConfirmMismatch,
		"Type your account's email address to confirm.")
	errGone = auth.Fail(http.StatusUnauthorized, protocol.CodeUnauthorized, "Sign in again.")
)

// maxExportEvents bounds the audit entries in an export.
const maxExportEvents = 5000

// Service deletes and exports accounts.
type Service struct {
	pool *pgxpool.Pool
	now  func() time.Time
	// Forget is called after a deletion with the account's device and vault
	// ids, so in-memory caches drop them.
	forgetDevice func(string)
	forgetVault  func(string)
}

// NewService returns the account service.
func NewService(pool *pgxpool.Pool, forgetDevice, forgetVault func(string)) *Service {
	return &Service{pool: pool, now: time.Now, forgetDevice: forgetDevice, forgetVault: forgetVault}
}

// Delete removes the account and everything stored for it: devices,
// sessions, keys, vaults, items and history. The audit log keeps a record
// that it happened (ids only).
func (s *Service) Delete(ctx context.Context, p *auth.Principal, confirm string) error {
	if p.DeviceStatus != protocol.DeviceActive {
		return errNotApproved
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var email string
	err = tx.QueryRow(ctx, "SELECT email FROM app.users WHERE id = $1 FOR UPDATE", p.UserID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return errGone
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(confirm), email) {
		return errConfirm
	}
	devices, err := ids(ctx, tx, "SELECT id::text FROM app.devices WHERE user_id = $1", p.UserID)
	if err != nil {
		return err
	}
	vaults, err := ids(ctx, tx, "SELECT id::text FROM app.vaults WHERE owner_user_id = $1", p.UserID)
	if err != nil {
		return err
	}
	// Everything else references the user or its vaults ON DELETE CASCADE.
	if _, err := tx.Exec(ctx, "DELETE FROM app.users WHERE id = $1", p.UserID); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "user.deleted"}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, d := range devices {
		s.forgetDevice(d)
	}
	for _, v := range vaults {
		s.forgetVault(v)
	}
	return nil
}

func ids(ctx context.Context, tx pgx.Tx, q string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Export returns everything stored about the account.
func (s *Service) Export(ctx context.Context, p *auth.Principal) (*protocol.AccountExport, error) {
	if p.DeviceStatus != protocol.DeviceActive {
		return nil, errNotApproved
	}
	out := &protocol.AccountExport{
		ExportedAt: s.now().UTC(),
		Note: "Everything VetroLog Cloud stores about your account. Item contents (connections, " +
			"queries, settings) are end-to-end encrypted: only your devices can read them, and they " +
			"are also on each of your devices.",
		Devices: []protocol.Device{}, Vaults: []protocol.ExportVault{}, Events: []protocol.AccountEvent{},
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, "SELECT id::text, email, name, picture, created_at FROM app.users WHERE id = $1", p.UserID).
		Scan(&out.User.ID, &out.User.Email, &out.User.Name, &out.User.Picture, &out.User.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errGone
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text, name, platform, surface, fingerprint, status, created_at, last_seen_at
		FROM app.devices WHERE user_id = $1 ORDER BY created_at`, p.UserID)
	if err != nil {
		return nil, err
	}
	if out.Devices, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Device, error) {
		var d protocol.Device
		err := r.Scan(&d.ID, &d.Name, &d.Platform, &d.Surface, &d.Fingerprint, &d.Status, &d.CreatedAt, &d.LastSeenAt)
		return d, err
	}); err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, "SELECT id::text, kind, current_key_version FROM app.vaults WHERE owner_user_id = $1 ORDER BY created_at", p.UserID)
	if err != nil {
		return nil, err
	}
	if out.Vaults, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.ExportVault, error) {
		var v protocol.ExportVault
		err := r.Scan(&v.ID, &v.Kind, &v.CurrentKeyVersion)
		return v, err
	}); err != nil {
		return nil, err
	}
	for i := range out.Vaults {
		rows, err := tx.Query(ctx, `SELECT id::text, item_type, rev, key_version, ciphertext, deleted,
			coalesce(updated_by::text, ''), updated_at FROM app.items WHERE vault_id = $1 ORDER BY rev`, out.Vaults[i].ID)
		if err != nil {
			return nil, err
		}
		if out.Vaults[i].Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Item, error) {
			var it protocol.Item
			err := r.Scan(&it.ID, &it.Type, &it.Rev, &it.KeyVersion, &it.Ciphertext, &it.Deleted, &it.UpdatedBy, &it.UpdatedAt)
			return it, err
		}); err != nil {
			return nil, err
		}
	}
	rows, err = tx.Query(ctx, `SELECT at, action, coalesce(device_id::text, ''), target FROM app.audit_events
		WHERE user_id = $1 ORDER BY id DESC LIMIT $2`, p.UserID, maxExportEvents)
	if err != nil {
		return nil, err
	}
	if out.Events, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.AccountEvent, error) {
		var e protocol.AccountEvent
		err := r.Scan(&e.At, &e.Action, &e.DeviceID, &e.Target)
		return e, err
	}); err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}
