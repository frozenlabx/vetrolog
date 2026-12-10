// Package keys stores the public half of VetroLog Cloud's end-to-end
// encryption: account and recovery public keys, vaults, and vault keys
// wrapped to devices or the recovery key. It also approves, renames and
// revokes devices. Nothing here can decrypt user data; the server only
// checks that every wrapped key was signed by one of the user's devices.
package keys

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/audit"
	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/protocol"
)

const recoveryChallengeTTL = 5 * time.Minute

var (
	errNotApproved = auth.Fail(http.StatusForbidden, protocol.CodeDeviceNotApproved,
		"This device is waiting for approval. Approve it on another signed-in device, or use your recovery key.")
	errNotSetUp = auth.Fail(http.StatusConflict, protocol.CodeNotSetUp, "Encryption is not set up for this account yet.")
	errNotFound = auth.Fail(http.StatusNotFound, protocol.CodeNotFound, "No such device.")
)

func badGrant(detail string) error {
	return auth.Fail(http.StatusBadRequest, protocol.CodeBadGrant, detail)
}

func invalid(detail string) error {
	return auth.Fail(http.StatusBadRequest, protocol.CodeInvalidRequest, detail)
}

// Service implements the keys and devices endpoints.
type Service struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	// forgetDevice drops a device's cached status after it is revoked.
	forgetDevice func(deviceID string)
	now          func() time.Time
}

// NewService builds the service; forgetDevice is auth.Service.ForgetDevice.
func NewService(pool *pgxpool.Pool, log *slog.Logger, forgetDevice func(string)) *Service {
	return &Service{pool: pool, log: log, forgetDevice: forgetDevice, now: time.Now}
}

func requireActive(p *auth.Principal) error {
	if p.DeviceStatus != protocol.DeviceActive {
		return errNotApproved
	}
	return nil
}

func (s *Service) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// vaultsLocked returns the user's vaults (personal for now), locking them.
func vaultsLocked(ctx context.Context, tx pgx.Tx, userID string) ([]protocol.Vault, error) {
	rows, err := tx.Query(ctx, `SELECT id, kind, current_key_version, rotating FROM app.vaults
		WHERE owner_user_id = $1 ORDER BY created_at FOR UPDATE`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Vault, error) {
		var v protocol.Vault
		err := r.Scan(&v.ID, &v.Kind, &v.CurrentKeyVersion, &v.Rotating)
		return v, err
	})
}

func signKeyOf(ctx context.Context, tx pgx.Tx, deviceID string) ([]byte, error) {
	var k []byte
	err := tx.QueryRow(ctx, "SELECT sign_pubkey FROM app.devices WHERE id = $1", deviceID).Scan(&k)
	return k, err
}

// checkGrants verifies that grants hold exactly one wrapped key for the
// current version of every vault, all to (granteeType, granteeID), all
// signed by signer.
func checkGrants(grants []protocol.WrappedGrant, vaults []protocol.Vault, granteeType, granteeID string, signer []byte) error {
	if len(grants) != len(vaults) {
		return badGrant(fmt.Sprintf("Expected a wrapped key for each of %d vault(s).", len(vaults)))
	}
	want := map[string]int{}
	for _, v := range vaults {
		want[v.ID] = v.CurrentKeyVersion
	}
	for _, g := range grants {
		version, ok := want[g.VaultID]
		switch {
		case !ok:
			return badGrant("A wrapped key is for an unknown or repeated vault.")
		case g.KeyVersion != version:
			return badGrant("A wrapped key is for an old key version.")
		case g.GranteeType != granteeType || g.GranteeID != granteeID:
			return badGrant("A wrapped key is for the wrong recipient.")
		case len(g.WrappedKey) < 8 || len(g.WrappedKey) > protocol.MaxWrappedKeySize || !bytes.HasPrefix(g.WrappedKey, []byte("VW")):
			return badGrant("A wrapped key is malformed.")
		case !protocol.VerifyGrant(signer, g):
			return badGrant("A wrapped key's signature does not verify.")
		}
		delete(want, g.VaultID)
	}
	return nil
}

func insertGrants(ctx context.Context, tx pgx.Tx, grants []protocol.WrappedGrant, grantedBy string) error {
	for _, g := range grants {
		if _, err := tx.Exec(ctx, `INSERT INTO app.vault_key_grants(vault_id, key_version, grantee_type, grantee_id, wrapped_key, granted_by, signature)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (vault_id, key_version, grantee_type, grantee_id) DO UPDATE
			SET wrapped_key = excluded.wrapped_key, granted_by = excluded.granted_by, signature = excluded.signature, created_at = now()`,
			g.VaultID, g.KeyVersion, g.GranteeType, g.GranteeID, g.WrappedKey, grantedBy, g.Signature); err != nil {
			return err
		}
	}
	return nil
}

func checkPublicKeys(enc, sign []byte, what string) error {
	if len(enc) != protocol.EncPublicKeySize || len(sign) != protocol.SignPublicKeySize {
		return invalid(what + " keys have the wrong size.")
	}
	return nil
}

// Setup stores the account's public keys and creates its personal vault,
// from the account's first (active) device. It can only happen once.
func (s *Service) Setup(ctx context.Context, p *auth.Principal, req protocol.CryptoSetupRequest) error {
	if err := requireActive(p); err != nil {
		return err
	}
	if err := checkPublicKeys(req.AccountEncPublicKey, req.AccountSignPublicKey, "Account"); err != nil {
		return err
	}
	if err := checkPublicKeys(req.RecoveryKEMPublicKey, req.RecoveryAuthPublicKey, "Recovery"); err != nil {
		return err
	}
	if _, err := uuid.Parse(req.VaultID); err != nil {
		return invalid("The vault id must be a UUID.")
	}
	vault := []protocol.Vault{{ID: req.VaultID, CurrentKeyVersion: 1}}
	var deviceGrants, recoveryGrants []protocol.WrappedGrant
	for _, g := range req.Grants {
		if g.GranteeType == protocol.GranteeRecovery {
			recoveryGrants = append(recoveryGrants, g)
		} else {
			deviceGrants = append(deviceGrants, g)
		}
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT 1 FROM app.users WHERE id = $1 FOR UPDATE", p.UserID); err != nil {
			return err
		}
		var done bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM app.user_keys WHERE user_id = $1)", p.UserID).Scan(&done); err != nil {
			return err
		}
		if done {
			return auth.Fail(http.StatusConflict, protocol.CodeAlreadySetUp, "Encryption is already set up for this account.")
		}
		signer, err := signKeyOf(ctx, tx, p.DeviceID)
		if err != nil {
			return err
		}
		if err := checkGrants(deviceGrants, vault, protocol.GranteeDevice, p.DeviceID, signer); err != nil {
			return err
		}
		if err := checkGrants(recoveryGrants, vault, protocol.GranteeRecovery, p.UserID, signer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO app.user_keys(user_id, enc_pubkey, sign_pubkey) VALUES ($1, $2, $3)",
			p.UserID, req.AccountEncPublicKey, req.AccountSignPublicKey); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO app.recovery(user_id, kem_pubkey, auth_pubkey) VALUES ($1, $2, $3)",
			p.UserID, req.RecoveryKEMPublicKey, req.RecoveryAuthPublicKey); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO app.vaults(id, kind, owner_user_id) VALUES ($1, 'personal', $2)", req.VaultID, p.UserID); err != nil {
			return err
		}
		if err := insertGrants(ctx, tx, req.Grants, p.DeviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "crypto.setup", Target: req.VaultID})
	})
}

// ConfirmRecovery records that the user re-typed their recovery key.
func (s *Service) ConfirmRecovery(ctx context.Context, p *auth.Principal) error {
	if err := requireActive(p); err != nil {
		return err
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE app.recovery SET confirmed_at = $2 WHERE user_id = $1", p.UserID, s.now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotSetUp
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "recovery.confirmed"})
	})
}

func scanDevices(rows pgx.Rows) ([]protocol.DevicePublic, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.DevicePublic, error) {
		var d protocol.DevicePublic
		err := r.Scan(&d.ID, &d.Name, &d.Platform, &d.Surface, &d.Fingerprint, &d.Status, &d.CreatedAt, &d.LastSeenAt, &d.EncPublicKey, &d.SignPublicKey)
		return d, err
	})
}

const deviceColumns = "id, name, platform, surface, fingerprint, status, created_at, last_seen_at, enc_pubkey, sign_pubkey"

// Keys returns what the calling device needs to get its vault keys. A
// device waiting for approval sees only itself.
func (s *Service) Keys(ctx context.Context, p *auth.Principal) (*protocol.Keys, error) {
	out := &protocol.Keys{Vaults: []protocol.Vault{}, Grants: []protocol.WrappedGrant{}, Devices: []protocol.DevicePublic{}}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var confirmed *time.Time
		err := tx.QueryRow(ctx, "SELECT kem_pubkey, confirmed_at FROM app.recovery WHERE user_id = $1", p.UserID).
			Scan(&out.RecoveryKEMPublicKey, &confirmed)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out.SetupDone = err == nil
		out.RecoveryConfirmed = confirmed != nil

		rows, err := tx.Query(ctx, "SELECT id, kind, current_key_version, rotating FROM app.vaults WHERE owner_user_id = $1 ORDER BY created_at", p.UserID)
		if err != nil {
			return err
		}
		if out.Vaults, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Vault, error) {
			var v protocol.Vault
			err := r.Scan(&v.ID, &v.Kind, &v.CurrentKeyVersion, &v.Rotating)
			return v, err
		}); err != nil {
			return err
		}

		rows, err = tx.Query(ctx, `SELECT g.vault_id, g.key_version, g.grantee_type, g.grantee_id, g.wrapped_key, g.signature, coalesce(g.granted_by::text, '')
			FROM app.vault_key_grants g JOIN app.vaults v ON v.id = g.vault_id
			WHERE v.owner_user_id = $1 AND g.grantee_type = 'device' AND g.grantee_id = $2
			ORDER BY g.vault_id, g.key_version`, p.UserID, p.DeviceID)
		if err != nil {
			return err
		}
		if out.Grants, err = collectGrants(rows); err != nil {
			return err
		}

		q := "SELECT " + deviceColumns + " FROM app.devices WHERE user_id = $1 ORDER BY created_at"
		args := []any{p.UserID}
		if p.DeviceStatus != protocol.DeviceActive {
			q = "SELECT " + deviceColumns + " FROM app.devices WHERE user_id = $1 AND id = $2"
			args = append(args, p.DeviceID)
		}
		rows, err = tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		out.Devices, err = scanDevices(rows)
		return err
	})
	return out, err
}

func collectGrants(rows pgx.Rows) ([]protocol.WrappedGrant, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.WrappedGrant, error) {
		var g protocol.WrappedGrant
		err := r.Scan(&g.VaultID, &g.KeyVersion, &g.GranteeType, &g.GranteeID, &g.WrappedKey, &g.Signature, &g.GrantedBy)
		return g, err
	})
}

// targetDevice locks another device of the caller's account.
func targetDevice(ctx context.Context, tx pgx.Tx, p *auth.Principal, id string) (status string, signKey []byte, err error) {
	if _, perr := uuid.Parse(id); perr != nil {
		return "", nil, errNotFound
	}
	err = tx.QueryRow(ctx, "SELECT status, sign_pubkey FROM app.devices WHERE id = $1 AND user_id = $2 FOR UPDATE", id, p.UserID).Scan(&status, &signKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, errNotFound
	}
	return status, signKey, err
}

// Approve lets a pending device in: an active device sends the current
// vault keys wrapped to it (after the user compared fingerprints).
func (s *Service) Approve(ctx context.Context, p *auth.Principal, deviceID string, req protocol.ApproveDeviceRequest) error {
	if err := requireActive(p); err != nil {
		return err
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		status, _, err := targetDevice(ctx, tx, p, deviceID)
		if err != nil {
			return err
		}
		if status != protocol.DevicePending {
			return auth.Fail(http.StatusConflict, protocol.CodeInvalidRequest, "That device is not waiting for approval.")
		}
		vaults, err := vaultsLocked(ctx, tx, p.UserID)
		if err != nil {
			return err
		}
		if len(vaults) == 0 {
			return errNotSetUp
		}
		signer, err := signKeyOf(ctx, tx, p.DeviceID)
		if err != nil {
			return err
		}
		if err := checkGrants(req.Grants, vaults, protocol.GranteeDevice, deviceID, signer); err != nil {
			return err
		}
		if err := insertGrants(ctx, tx, req.Grants, p.DeviceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE app.devices SET status = 'active' WHERE id = $1", deviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "device.approved", Target: deviceID})
	})
	if err == nil {
		s.forgetDevice(deviceID)
	}
	return err
}

// Deny refuses a pending device and signs it out.
func (s *Service) Deny(ctx context.Context, p *auth.Principal, deviceID string) error {
	if err := requireActive(p); err != nil {
		return err
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		status, _, err := targetDevice(ctx, tx, p, deviceID)
		if err != nil {
			return err
		}
		if status != protocol.DevicePending {
			return auth.Fail(http.StatusConflict, protocol.CodeInvalidRequest, "That device is not waiting for approval.")
		}
		if err := s.revokeLocked(ctx, tx, deviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "device.denied", Target: deviceID})
	})
	if err == nil {
		s.forgetDevice(deviceID)
	}
	return err
}

func (s *Service) revokeLocked(ctx context.Context, tx pgx.Tx, deviceID string) error {
	now := s.now()
	if _, err := tx.Exec(ctx, "UPDATE app.devices SET status = 'revoked', revoked_at = $2 WHERE id = $1", deviceID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM app.vault_key_grants WHERE grantee_type = 'device' AND grantee_id = $1", deviceID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE app.refresh_tokens SET revoked_at = $2 WHERE device_id = $1 AND revoked_at IS NULL", deviceID, now)
	return err
}

// Revoke signs another device out for good and removes its wrapped keys.
// If it was active, it may have copied the vault keys: the caller must
// rotate them (RotationRequired).
func (s *Service) Revoke(ctx context.Context, p *auth.Principal, deviceID string) (*protocol.RevokeDeviceResponse, error) {
	if err := requireActive(p); err != nil {
		return nil, err
	}
	if deviceID == p.DeviceID {
		return nil, invalid("To remove this device, sign out instead.")
	}
	var out protocol.RevokeDeviceResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		status, _, err := targetDevice(ctx, tx, p, deviceID)
		if err != nil {
			return err
		}
		if status == protocol.DeviceRevoked {
			return nil
		}
		out.RotationRequired = status == protocol.DeviceActive
		if err := s.revokeLocked(ctx, tx, deviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "device.revoked", Target: deviceID})
	})
	if err == nil {
		s.forgetDevice(deviceID)
	}
	return &out, err
}

// Rename changes a device's display name.
func (s *Service) Rename(ctx context.Context, p *auth.Principal, deviceID, name string) error {
	if err := requireActive(p); err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 || strings.ContainsAny(name, "\x00\r\n") {
		return invalid("Device name must be 1–100 characters.")
	}
	tag, err := s.pool.Exec(ctx, "UPDATE app.devices SET name = $3 WHERE id = $1 AND user_id = $2 AND status <> 'revoked'", deviceID, p.UserID, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	return nil
}

// RecoveryChallenge starts recovery on the calling device: a fresh
// challenge to sign with the recovery key, and the vault keys wrapped to it.
func (s *Service) RecoveryChallenge(ctx context.Context, p *auth.Principal) (*protocol.RecoveryChallenge, error) {
	out := &protocol.RecoveryChallenge{Challenge: make([]byte, 32), ExpiresAt: s.now().Add(recoveryChallengeTTL)}
	if _, err := rand.Read(out.Challenge); err != nil {
		return nil, err
	}
	out.ChallengeID = uuid.Must(uuid.NewV7()).String()
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM app.recovery WHERE user_id = $1)", p.UserID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errNotSetUp
		}
		if _, err := tx.Exec(ctx, "INSERT INTO app.recovery_challenges(id, user_id, device_id, challenge, expires_at) VALUES ($1, $2, $3, $4, $5)",
			out.ChallengeID, p.UserID, p.DeviceID, out.Challenge, out.ExpiresAt); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT g.vault_id, g.key_version, g.grantee_type, g.grantee_id, g.wrapped_key, g.signature, coalesce(g.granted_by::text, '')
			FROM app.vault_key_grants g JOIN app.vaults v ON v.id = g.vault_id
			WHERE v.owner_user_id = $1 AND g.grantee_type = 'recovery' AND g.grantee_id = $1 AND g.key_version = v.current_key_version`, p.UserID)
		if err != nil {
			return err
		}
		out.Grants, err = collectGrants(rows)
		return err
	})
	return out, err
}

// RecoveryComplete proves the recovery key (signed challenge) and stores
// the vault keys wrapped to this device, which becomes active.
func (s *Service) RecoveryComplete(ctx context.Context, p *auth.Principal, req protocol.RecoveryCompleteRequest) error {
	if _, err := uuid.Parse(req.ChallengeID); err != nil {
		return invalid("Missing recovery challenge.")
	}
	wrongKey := auth.Fail(http.StatusForbidden, protocol.CodeUnauthorized, "That recovery key is not the one for this account.")
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var challenge []byte
		err := tx.QueryRow(ctx, `UPDATE app.recovery_challenges SET used_at = $4
			WHERE id = $1 AND user_id = $2 AND device_id = $3 AND used_at IS NULL AND expires_at > $4
			RETURNING challenge`, req.ChallengeID, p.UserID, p.DeviceID, s.now()).Scan(&challenge)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.Fail(http.StatusConflict, protocol.CodeInvalidRequest, "This recovery attempt expired. Please start again.")
		}
		if err != nil {
			return err
		}
		var authKey []byte
		if err := tx.QueryRow(ctx, "SELECT auth_pubkey FROM app.recovery WHERE user_id = $1", p.UserID).Scan(&authKey); err != nil {
			return err
		}
		if !protocol.VerifyRecoveryChallenge(authKey, challenge, req.Signature) {
			// Commit the spent challenge, then refuse.
			if err := audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "recovery.failed"}); err != nil {
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			return wrongKey
		}
		vaults, err := vaultsLocked(ctx, tx, p.UserID)
		if err != nil {
			return err
		}
		signer, err := signKeyOf(ctx, tx, p.DeviceID)
		if err != nil {
			return err
		}
		if err := checkGrants(req.Grants, vaults, protocol.GranteeDevice, p.DeviceID, signer); err != nil {
			return err
		}
		if err := insertGrants(ctx, tx, req.Grants, p.DeviceID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE app.devices SET status = 'active' WHERE id = $1 AND status <> 'revoked'", p.DeviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "device.recovered"})
	})
	if err == nil {
		s.forgetDevice(p.DeviceID)
	}
	return err
}

// RotateRecovery replaces the recovery key (its public keys and the vault
// keys wrapped to it). The user must confirm the new one again.
func (s *Service) RotateRecovery(ctx context.Context, p *auth.Principal, req protocol.RecoveryRotateRequest) error {
	if err := requireActive(p); err != nil {
		return err
	}
	if err := checkPublicKeys(req.KEMPublicKey, req.AuthPublicKey, "Recovery"); err != nil {
		return err
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		vaults, err := vaultsLocked(ctx, tx, p.UserID)
		if err != nil {
			return err
		}
		if len(vaults) == 0 {
			return errNotSetUp
		}
		signer, err := signKeyOf(ctx, tx, p.DeviceID)
		if err != nil {
			return err
		}
		if err := checkGrants(req.Grants, vaults, protocol.GranteeRecovery, p.UserID, signer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE app.recovery SET kem_pubkey = $2, auth_pubkey = $3, confirmed_at = NULL, rotated_at = $4 WHERE user_id = $1`,
			p.UserID, req.KEMPublicKey, req.AuthPublicKey, s.now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM app.vault_key_grants g USING app.vaults v
			WHERE g.vault_id = v.id AND v.owner_user_id = $1 AND g.grantee_type = 'recovery'`, p.UserID); err != nil {
			return err
		}
		if err := insertGrants(ctx, tx, req.Grants, p.DeviceID); err != nil {
			return err
		}
		return audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "recovery.rotated"})
	})
}
