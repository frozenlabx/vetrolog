// Package auth signs users in with Google and issues the API's own tokens.
//
//   - The app gets a one-time nonce, signs in with Google (the nonce goes
//     into the ID token), and exchanges the ID token here.
//   - Access tokens: Ed25519 JWTs, 10 minutes.
//   - Refresh tokens: random, stored only as keyed hashes, rotated on every
//     use, and usable only with a signature from the device's own key.
//     Reusing a spent token (theft) signs that sign-in out everywhere.
package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/audit"
	"vetrolog/cloud/internal/config"
	"vetrolog/cloud/protocol"
)

const (
	nonceTTL = 10 * time.Minute
	// A spent refresh token presented again within this window is most
	// likely the app's other process (desktop + VS Code) racing, not theft.
	reuseGrace = 30 * time.Second
	// Device signatures must be this fresh.
	signatureSkew = 5 * time.Minute
)

// Error is a failure the client should see, with a stable code.
type Error struct {
	Status int
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

// Fail makes an Error.
func Fail(status int, code, detail string) *Error {
	return &Error{Status: status, Code: code, Detail: detail}
}

func fail(status int, code, detail string) *Error { return Fail(status, code, detail) }

var (
	errSignInAgain = fail(http.StatusUnauthorized, protocol.CodeUnauthorized, "Please sign in again.")
	errRevoked     = fail(http.StatusUnauthorized, protocol.CodeDeviceRevoked, "This device was signed out. Please sign in again.")
)

// Principal is the caller of an authenticated request.
type Principal struct {
	UserID       string
	DeviceID     string
	FamilyID     string
	DeviceStatus string
}

// Service implements sign-in.
type Service struct {
	devFlow deviceFlow // sign-in with a code (device_flow.go)
	pool    *pgxpool.Pool
	cfg     config.Config
	tokens  *Tokens
	google  IDTokenVerifier
	log     *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	devices map[string]cachedDevice
}

type cachedDevice struct {
	status string // device status, or protocol.DeviceRevoked if the user is not active
	until  time.Time
}

// NewService builds the sign-in service. cfg.CheckAuth must pass.
func NewService(pool *pgxpool.Pool, cfg config.Config, google IDTokenVerifier, log *slog.Logger) *Service {
	return &Service{
		pool:    pool,
		cfg:     cfg,
		tokens:  NewTokens(cfg.TokenSigningKey, cfg.TokenVerifyKeys, cfg.AccessTokenTTL),
		google:  google,
		log:     log,
		now:     time.Now,
		devices: map[string]cachedDevice{},
	}
}

// Nonce starts a sign-in.
func (s *Service) Nonce(ctx context.Context) (*protocol.NonceResponse, error) {
	nonce, hash, err := newNonce()
	if err != nil {
		return nil, err
	}
	id := uuid.Must(uuid.NewV7()).String()
	exp := s.now().Add(nonceTTL)
	if _, err := s.pool.Exec(ctx, "INSERT INTO app.auth_nonces(id, nonce_hash, expires_at) VALUES ($1, $2, $3)", id, hash, exp); err != nil {
		return nil, err
	}
	return &protocol.NonceResponse{NonceID: id, Nonce: nonce, ExpiresAt: exp}, nil
}

func validateDevice(d *protocol.DeviceRegistration) error {
	d.Name = strings.TrimSpace(d.Name)
	switch {
	case d.Name == "" || utf8.RuneCountInString(d.Name) > 100 || strings.ContainsAny(d.Name, "\x00\r\n"):
		return fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "Device name must be 1–100 characters.")
	case d.Platform != "darwin" && d.Platform != "windows" && d.Platform != "linux":
		return fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "Unknown device platform.")
	case d.Surface != protocol.SurfaceDesktop && d.Surface != protocol.SurfaceVSCode:
		return fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "Unknown app surface.")
	case len(d.SignPublicKey) != protocol.SignPublicKeySize || len(d.EncPublicKey) != protocol.EncPublicKeySize:
		return fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "Device keys have the wrong size.")
	}
	return nil
}

// SignInWithGoogle exchanges a Google ID token for a session on a new device.
func (s *Service) SignInWithGoogle(ctx context.Context, req protocol.GoogleSignInRequest) (*protocol.Session, error) {
	if err := validateDevice(&req.Device); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(req.NonceID); err != nil || req.IDToken == "" {
		return nil, fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "Missing sign-in details.")
	}
	id, err := s.google.Verify(ctx, req.IDToken)
	if err != nil {
		s.log.Info("google id token rejected", "error", err)
		return nil, fail(http.StatusUnauthorized, protocol.CodeUnauthorized, "Google sign-in could not be verified. Please try again.")
	}
	if !id.EmailVerified || id.Email == "" || id.Subject == "" {
		return nil, fail(http.StatusForbidden, protocol.CodeUnauthorized, "Your Google account's email address is not verified.")
	}

	// The nonce is single use and must be the one in the ID token.
	consumeNonce := func(tx pgx.Tx, now time.Time) error {
		tag, err := tx.Exec(ctx, `UPDATE app.auth_nonces SET used_at = $3
			WHERE id = $1 AND nonce_hash = $2 AND used_at IS NULL AND expires_at > $3`,
			req.NonceID, nonceHash(id.Nonce), now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fail(http.StatusUnauthorized, protocol.CodeUnauthorized, "This sign-in expired. Please try again.")
		}
		return nil
	}
	return s.signIn(ctx, id, req.Device, consumeNonce)
}

// signIn creates (or finds) the user of a verified Google identity and
// registers the device. check runs first inside the transaction.
func (s *Service) signIn(ctx context.Context, id *Identity, reg protocol.DeviceRegistration, check func(tx pgx.Tx, now time.Time) error) (*protocol.Session, error) {
	now := s.now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if check != nil {
		if err := check(tx, now); err != nil {
			return nil, err
		}
	}

	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM app.users WHERE google_sub = $1)", id.Subject).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists && !s.cfg.SignupsOpen {
		return nil, fail(http.StatusForbidden, protocol.CodeSignupsClosed, "New sign-ups are paused on this server for now. Your data stays on your device; please try again later.")
	}
	var user protocol.User
	var userStatus string
	err = tx.QueryRow(ctx, `INSERT INTO app.users(id, google_sub, email, name, picture)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (google_sub) DO UPDATE SET email = excluded.email, name = excluded.name,
			picture = excluded.picture, updated_at = now()
		RETURNING id, email, name, picture, created_at, status`,
		uuid.Must(uuid.NewV7()).String(), id.Subject, id.Email, id.Name, id.Picture,
	).Scan(&user.ID, &user.Email, &user.Name, &user.Picture, &user.CreatedAt, &userStatus)
	if err != nil {
		return nil, err
	}
	if userStatus != "active" {
		return nil, fail(http.StatusForbidden, protocol.CodeUnauthorized, "This account is not active.")
	}

	// Serialize this user's sign-ins: only the very first device is trusted
	// without approval. Once encryption is set up, a new device always needs
	// another device's approval or the recovery key, even if every other
	// device has signed out (a stolen Google account alone gets nothing).
	if _, err := tx.Exec(ctx, "SELECT 1 FROM app.users WHERE id = $1 FOR UPDATE", user.ID); err != nil {
		return nil, err
	}
	var active int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM app.devices WHERE user_id = $1 AND status = 'active')
		+ (SELECT count(*) FROM app.user_keys WHERE user_id = $1)`, user.ID).Scan(&active); err != nil {
		return nil, err
	}
	dev := protocol.Device{
		ID:          uuid.Must(uuid.NewV7()).String(),
		Name:        reg.Name,
		Platform:    reg.Platform,
		Surface:     reg.Surface,
		Fingerprint: protocol.DeviceFingerprint(reg.EncPublicKey, reg.SignPublicKey),
		Status:      protocol.DevicePending,
	}
	if active == 0 {
		dev.Status = protocol.DeviceActive
	}
	err = tx.QueryRow(ctx, `INSERT INTO app.devices(id, user_id, name, platform, surface, enc_pubkey, sign_pubkey, fingerprint, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING created_at, last_seen_at`,
		dev.ID, user.ID, dev.Name, dev.Platform, dev.Surface, reg.EncPublicKey, reg.SignPublicKey, dev.Fingerprint, dev.Status,
	).Scan(&dev.CreatedAt, &dev.LastSeenAt)
	if err != nil {
		return nil, err
	}

	family := uuid.Must(uuid.NewV7()).String()
	refresh, refreshExp, err := s.insertRefresh(ctx, tx, user.ID, dev.ID, family, "", now, now.Add(s.cfg.RefreshFamilyTTL))
	if err != nil {
		return nil, err
	}
	if !exists {
		if err := audit.Append(ctx, tx, audit.Event{UserID: user.ID, DeviceID: dev.ID, Action: "user.created"}); err != nil {
			return nil, err
		}
	}
	if err := audit.Append(ctx, tx, audit.Event{UserID: user.ID, DeviceID: dev.ID, Action: "user.signed_in", Target: dev.Status}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	access, accessExp, err := s.tokens.Issue(user.ID, dev.ID, family, now)
	if err != nil {
		return nil, err
	}
	return &protocol.Session{
		AccessToken: access, AccessTokenExpiresAt: accessExp,
		RefreshToken: refresh, RefreshTokenExpiresAt: refreshExp,
		User: user, Device: dev,
	}, nil
}

func (s *Service) insertRefresh(ctx context.Context, tx pgx.Tx, userID, deviceID, family, parent string, now, familyExp time.Time) (string, time.Time, error) {
	token, err := newRefreshToken()
	if err != nil {
		return "", time.Time{}, err
	}
	exp := now.Add(s.cfg.RefreshTTL)
	if exp.After(familyExp) {
		exp = familyExp
	}
	_, err = tx.Exec(ctx, `INSERT INTO app.refresh_tokens(id, family_id, user_id, device_id, token_hash, parent_id, created_at, expires_at, family_expires_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, $8, $9)`,
		uuid.Must(uuid.NewV7()).String(), family, userID, deviceID, hashRefresh(s.cfg.RefreshPepper, token), parent, now, exp, familyExp)
	return token, exp, err
}

// Refresh spends a refresh token (signed by its device) for a new session.
func (s *Service) Refresh(ctx context.Context, token, signature, signedAt string) (*protocol.Session, error) {
	if !validRefreshToken(token) {
		return nil, errSignInAgain
	}
	now := s.now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var (
		rtID, family, userID, deviceID string
		exp, familyExp                 time.Time
		usedAt, revokedAt              *time.Time
		signKey                        []byte
		deviceStatus, userStatus       string
	)
	err = tx.QueryRow(ctx, `SELECT rt.id, rt.family_id, rt.user_id, rt.device_id, rt.expires_at, rt.family_expires_at,
			rt.used_at, rt.revoked_at, d.sign_pubkey, d.status, u.status
		FROM app.refresh_tokens rt
		JOIN app.devices d ON d.id = rt.device_id
		JOIN app.users u ON u.id = rt.user_id
		WHERE rt.token_hash = $1
		FOR UPDATE OF rt`, hashRefresh(s.cfg.RefreshPepper, token),
	).Scan(&rtID, &family, &userID, &deviceID, &exp, &familyExp, &usedAt, &revokedAt, &signKey, &deviceStatus, &userStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errSignInAgain
	}
	if err != nil {
		return nil, err
	}

	// Only the device holding the key may use the token. Checked before
	// reuse detection, so someone without the key cannot sign a user out.
	if !verifyDeviceSignature(signKey, token, signature, signedAt, now) {
		return nil, errSignInAgain
	}
	if revokedAt != nil {
		return nil, errSignInAgain
	}
	if usedAt != nil {
		if now.Sub(*usedAt) <= reuseGrace {
			return nil, fail(http.StatusConflict, protocol.CodeRefreshInProgress, "This session was just refreshed by another VetroLog window.")
		}
		// A spent token came back: assume it was stolen.
		if _, err := tx.Exec(ctx, "UPDATE app.refresh_tokens SET revoked_at = $2 WHERE family_id = $1 AND revoked_at IS NULL", family, now); err != nil {
			return nil, err
		}
		if err := audit.Append(ctx, tx, audit.Event{UserID: userID, DeviceID: deviceID, Action: "refresh_token.reused", Target: family}); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		s.log.Warn("refresh token reused; sign-in revoked", "user_id", userID, "device_id", deviceID)
		return nil, errSignInAgain
	}
	if now.After(exp) || now.After(familyExp) {
		return nil, errSignInAgain
	}
	if deviceStatus == protocol.DeviceRevoked || userStatus != "active" {
		return nil, errRevoked
	}

	if _, err := tx.Exec(ctx, "UPDATE app.refresh_tokens SET used_at = $2 WHERE id = $1", rtID, now); err != nil {
		return nil, err
	}
	refresh, refreshExp, err := s.insertRefresh(ctx, tx, userID, deviceID, family, rtID, now, familyExp)
	if err != nil {
		return nil, err
	}
	var sess protocol.Session
	sess.Device, sess.User, err = loadMe(ctx, tx, userID, deviceID, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.cacheDevice(deviceID, sess.Device.Status)
	access, accessExp, err := s.tokens.Issue(userID, deviceID, family, now)
	if err != nil {
		return nil, err
	}
	sess.AccessToken, sess.AccessTokenExpiresAt = access, accessExp
	sess.RefreshToken, sess.RefreshTokenExpiresAt = refresh, refreshExp
	return &sess, nil
}

func verifyDeviceSignature(pub []byte, token, sigB64, signedAt string, now time.Time) bool {
	ts, err := strconv.ParseInt(signedAt, 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(ts, 0)); d > signatureSkew || d < -signatureSkew {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	return ed25519.Verify(pub, protocol.RefreshSignaturePayload(token, ts), sig)
}

// loadMe reads the user and device (and marks the device as seen).
func loadMe(ctx context.Context, q pgx.Tx, userID, deviceID string, now time.Time) (protocol.Device, protocol.User, error) {
	var d protocol.Device
	var u protocol.User
	err := q.QueryRow(ctx, `UPDATE app.devices SET last_seen_at = $3 WHERE id = $2 AND user_id = $1
		RETURNING id, name, platform, surface, fingerprint, status, created_at, last_seen_at`, userID, deviceID, now,
	).Scan(&d.ID, &d.Name, &d.Platform, &d.Surface, &d.Fingerprint, &d.Status, &d.CreatedAt, &d.LastSeenAt)
	if err != nil {
		return d, u, err
	}
	err = q.QueryRow(ctx, "SELECT id, email, name, picture, created_at FROM app.users WHERE id = $1", userID).
		Scan(&u.ID, &u.Email, &u.Name, &u.Picture, &u.CreatedAt)
	return d, u, err
}

// Me returns the caller's account and device.
func (s *Service) Me(ctx context.Context, p *Principal) (*protocol.Me, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	d, u, err := loadMe(ctx, tx, p.UserID, p.DeviceID, s.now())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errSignInAgain
	}
	if err != nil {
		return nil, err
	}
	return &protocol.Me{User: u, Device: d}, tx.Commit(ctx)
}

// SignOut removes the calling device: its sessions end, it is marked
// revoked, and the vault keys wrapped to it are deleted.
func (s *Service) SignOut(ctx context.Context, p *Principal) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	now := s.now()
	// The app forgets its device keys on sign-out, so the device is gone for
	// good: end all its sessions and drop the vault keys wrapped to it.
	if _, err := tx.Exec(ctx, "UPDATE app.refresh_tokens SET revoked_at = $3 WHERE device_id = $1 AND user_id = $2 AND revoked_at IS NULL",
		p.DeviceID, p.UserID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE app.devices SET status = 'revoked', revoked_at = $3 WHERE id = $1 AND user_id = $2",
		p.DeviceID, p.UserID, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM app.vault_key_grants WHERE grantee_type = 'device' AND grantee_id = $1", p.DeviceID); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, audit.Event{UserID: p.UserID, DeviceID: p.DeviceID, Action: "user.signed_out"}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.ForgetDevice(p.DeviceID)
	return nil
}

// Authenticate checks a request's bearer token. Device status comes from
// memory when fresh, so idle polling does not wake the database.
func (s *Service) Authenticate(ctx context.Context, header string) (*Principal, error) {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || raw == "" {
		return nil, errSignInAgain
	}
	c, err := s.tokens.Verify(raw)
	if errors.Is(err, ErrTokenExpired) {
		return nil, fail(http.StatusUnauthorized, protocol.CodeTokenExpired, "Your session needs refreshing.")
	}
	if err != nil {
		return nil, errSignInAgain
	}
	status, err := s.deviceStatus(ctx, c.Subject, c.DeviceID)
	if err != nil {
		return nil, err
	}
	if status == protocol.DeviceRevoked {
		return nil, errRevoked
	}
	return &Principal{UserID: c.Subject, DeviceID: c.DeviceID, FamilyID: c.FamilyID, DeviceStatus: status}, nil
}

func (s *Service) deviceStatus(ctx context.Context, userID, deviceID string) (string, error) {
	s.mu.Lock()
	cd, ok := s.devices[deviceID]
	s.mu.Unlock()
	if ok && s.now().Before(cd.until) {
		return cd.status, nil
	}
	var dev, user string
	err := s.pool.QueryRow(ctx, `SELECT d.status, u.status FROM app.devices d JOIN app.users u ON u.id = d.user_id
		WHERE d.id = $1 AND d.user_id = $2`, deviceID, userID).Scan(&dev, &user)
	if errors.Is(err, pgx.ErrNoRows) {
		dev = protocol.DeviceRevoked
	} else if err != nil {
		return "", fmt.Errorf("device status: %w", err)
	}
	if user != "" && user != "active" {
		dev = protocol.DeviceRevoked
	}
	s.cacheDevice(deviceID, dev)
	return dev, nil
}

func (s *Service) cacheDevice(deviceID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.devices) > 10_000 { // bound memory
		for k, v := range s.devices {
			if now.After(v.until) {
				delete(s.devices, k)
			}
		}
	}
	s.devices[deviceID] = cachedDevice{status: status, until: now.Add(s.cfg.DeviceCacheTTL)}
}

// ForgetDevice drops a device's cached status (call after revoking it).
func (s *Service) ForgetDevice(deviceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.devices, deviceID)
}
