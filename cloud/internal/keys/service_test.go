package keys

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/testutil"
	"vetrolog/cloud/protocol"
)

const clientID = "app.apps.googleusercontent.com"

type world struct {
	t      *testing.T
	auth   *auth.Service
	keys   *Service
	google *testutil.FakeGoogle
	pool   *pgxpool.Pool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool := testutil.Database(t)
	g := testutil.NewFakeGoogle(t)
	cfg := testutil.Config(t, clientID)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := auth.NewService(pool, cfg, auth.NewGoogleVerifier(cfg.GoogleClientIDs, g.Issuer, g.JWKSURL), log)
	return &world{t: t, auth: a, keys: NewService(pool, log, a.ForgetDevice), google: g, pool: pool}
}

// dev is a signed-in device with its signing key.
type dev struct {
	w       *world
	sign    ed25519.PrivateKey
	session *protocol.Session
}

func (w *world) signIn(sub string) *dev {
	w.t.Helper()
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enc := make([]byte, protocol.EncPublicKeySize)
	_, _ = rand.Read(enc)
	n, _ := w.auth.Nonce(ctx)
	s, err := w.auth.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
		IDToken: w.google.IDToken(w.t, sub, clientID, n.Nonce, nil), NonceID: n.NonceID,
		Device: protocol.DeviceRegistration{Name: sub + "-device", Platform: "linux", Surface: "desktop", EncPublicKey: enc, SignPublicKey: pub},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return &dev{w: w, sign: priv, session: s}
}

// p is the device's current principal (fresh status each time).
func (d *dev) p() *auth.Principal {
	d.w.auth.ForgetDevice(d.session.Device.ID)
	p, err := d.w.auth.Authenticate(context.Background(), "Bearer "+d.session.AccessToken)
	if err != nil {
		d.w.t.Fatalf("authenticate %s: %v", d.session.Device.Name, err)
	}
	return p
}

// grant wraps (pretend) a key to a grantee, signed by this device.
func (d *dev) grant(vault string, version int, typ, id string) protocol.WrappedGrant {
	wrapped := append([]byte("VW\x01\x01"), make([]byte, 1100)...)
	_, _ = rand.Read(wrapped[4:])
	g := protocol.WrappedGrant{VaultID: vault, KeyVersion: version, GranteeType: typ, GranteeID: id, WrappedKey: wrapped}
	g.Signature = ed25519.Sign(d.sign, protocol.GrantStatement(g))
	return g
}

func randKey(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// setup sets up encryption from d; returns the vault id and recovery auth key.
func (d *dev) setup() (string, ed25519.PrivateKey) {
	d.w.t.Helper()
	vault := uuid.Must(uuid.NewV7()).String()
	rpub, rpriv, _ := ed25519.GenerateKey(rand.Reader)
	err := d.w.keys.Setup(context.Background(), d.p(), protocol.CryptoSetupRequest{
		AccountEncPublicKey: randKey(protocol.EncPublicKeySize), AccountSignPublicKey: randKey(32),
		RecoveryKEMPublicKey: randKey(protocol.EncPublicKeySize), RecoveryAuthPublicKey: rpub,
		VaultID: vault,
		Grants: []protocol.WrappedGrant{
			d.grant(vault, 1, protocol.GranteeDevice, d.session.Device.ID),
			d.grant(vault, 1, protocol.GranteeRecovery, d.session.User.ID),
		},
	})
	if err != nil {
		d.w.t.Fatal(err)
	}
	return vault, rpriv
}

func code(err error) string {
	var ae *auth.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	if err == nil {
		return ""
	}
	return "internal: " + err.Error()
}

func TestSetupApproveRevoke(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	laptop := w.signIn("ann")
	vault, _ := laptop.setup()

	k, err := w.keys.Keys(ctx, laptop.p())
	if err != nil || !k.SetupDone || len(k.Vaults) != 1 || len(k.Grants) != 1 || k.Grants[0].GrantedBy != laptop.session.Device.ID {
		t.Fatalf("keys after setup: %+v %v", k, err)
	}
	if !protocol.VerifyGrant(k.Devices[0].SignPublicKey, k.Grants[0]) {
		t.Fatal("stored grant does not verify against the granting device's key")
	}
	if code(laptop.w.keys.Setup(ctx, laptop.p(), protocol.CryptoSetupRequest{})) == "" {
		t.Fatal("second setup accepted")
	}

	desktop := w.signIn("ann")
	if desktop.session.Device.Status != protocol.DevicePending {
		t.Fatal("second device not pending")
	}
	// A pending device sees only itself and gets no keys.
	k, _ = w.keys.Keys(ctx, desktop.p())
	if len(k.Grants) != 0 || len(k.Devices) != 1 {
		t.Fatalf("pending device sees %d grants, %d devices", len(k.Grants), len(k.Devices))
	}
	// …and cannot approve itself or anyone.
	if err := w.keys.Approve(ctx, desktop.p(), desktop.session.Device.ID, protocol.ApproveDeviceRequest{
		Grants: []protocol.WrappedGrant{desktop.grant(vault, 1, protocol.GranteeDevice, desktop.session.Device.ID)},
	}); code(err) != protocol.CodeDeviceNotApproved {
		t.Fatalf("self-approval: %v", err)
	}

	id := desktop.session.Device.ID
	for name, g := range map[string]protocol.WrappedGrant{
		"signed by the new device": desktop.grant(vault, 1, protocol.GranteeDevice, id),
		"old key version":          laptop.grant(vault, 0, protocol.GranteeDevice, id),
		"other recipient":          laptop.grant(vault, 1, protocol.GranteeDevice, laptop.session.Device.ID),
		"unknown vault":            laptop.grant(uuid.NewString(), 1, protocol.GranteeDevice, id),
	} {
		if err := w.keys.Approve(ctx, laptop.p(), id, protocol.ApproveDeviceRequest{Grants: []protocol.WrappedGrant{g}}); code(err) != protocol.CodeBadGrant {
			t.Errorf("approve with grant %s: %v", name, err)
		}
	}
	tampered := laptop.grant(vault, 1, protocol.GranteeDevice, id)
	tampered.WrappedKey[10] ^= 1 // the server swapped the key
	if err := w.keys.Approve(ctx, laptop.p(), id, protocol.ApproveDeviceRequest{Grants: []protocol.WrappedGrant{tampered}}); code(err) != protocol.CodeBadGrant {
		t.Errorf("approve with tampered key: %v", err)
	}

	if err := w.keys.Approve(ctx, laptop.p(), id, protocol.ApproveDeviceRequest{
		Grants: []protocol.WrappedGrant{laptop.grant(vault, 1, protocol.GranteeDevice, id)},
	}); err != nil {
		t.Fatal(err)
	}
	k, _ = w.keys.Keys(ctx, desktop.p())
	if desktop.p().DeviceStatus != protocol.DeviceActive || len(k.Grants) != 1 || len(k.Devices) != 2 {
		t.Fatalf("after approval: status %s, %d grants, %d devices", desktop.p().DeviceStatus, len(k.Grants), len(k.Devices))
	}

	if err := w.keys.Rename(ctx, desktop.p(), laptop.session.Device.ID, "Work laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.keys.Revoke(ctx, desktop.p(), desktop.session.Device.ID); code(err) != protocol.CodeInvalidRequest {
		t.Fatalf("revoking itself: %v", err)
	}
	res, err := w.keys.Revoke(ctx, laptop.p(), id)
	if err != nil || !res.RotationRequired {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	if _, err := w.auth.Authenticate(ctx, "Bearer "+desktop.session.AccessToken); code(err) != protocol.CodeDeviceRevoked {
		t.Fatalf("revoked device still signed in: %v", err)
	}
	k, _ = w.keys.Keys(ctx, laptop.p())
	for _, d := range k.Devices {
		if d.ID == id && d.Status != protocol.DeviceRevoked {
			t.Fatal("revoked device listed as", d.Status)
		}
	}
}

func TestDenyAndCrossAccount(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	owner := w.signIn("bea")
	vault, _ := owner.setup()
	pending := w.signIn("bea")
	stranger := w.signIn("cyd")

	// Another account cannot see or act on this account's devices.
	if err := w.keys.Approve(ctx, stranger.p(), pending.session.Device.ID, protocol.ApproveDeviceRequest{
		Grants: []protocol.WrappedGrant{stranger.grant(vault, 1, protocol.GranteeDevice, pending.session.Device.ID)},
	}); code(err) != protocol.CodeDeviceNotApproved && code(err) != protocol.CodeNotFound {
		t.Fatalf("stranger approved: %v", err)
	}
	strangerVault, _ := stranger.setup()
	_ = strangerVault
	if err := w.keys.Approve(ctx, stranger.p(), pending.session.Device.ID, protocol.ApproveDeviceRequest{}); code(err) != protocol.CodeNotFound {
		t.Fatalf("stranger (set up) approved another account's device: %v", err)
	}
	if _, err := w.keys.Revoke(ctx, stranger.p(), owner.session.Device.ID); code(err) != protocol.CodeNotFound {
		t.Fatalf("stranger revoked: %v", err)
	}

	if err := w.keys.Deny(ctx, owner.p(), pending.session.Device.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.auth.Authenticate(ctx, "Bearer "+pending.session.AccessToken); code(err) != protocol.CodeDeviceRevoked {
		t.Fatalf("denied device still signed in: %v", err)
	}
}

func TestRecovery(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	old := w.signIn("dee")
	vault, recoveryAuth := old.setup()

	// All devices lost: a new device signs in (pending) and recovers.
	fresh := w.signIn("dee")
	ch, err := w.keys.RecoveryChallenge(ctx, fresh.p())
	if err != nil || len(ch.Grants) != 1 || ch.Grants[0].GranteeType != protocol.GranteeRecovery {
		t.Fatalf("challenge: %+v %v", ch, err)
	}
	sign := func(key ed25519.PrivateKey, challenge []byte) []byte {
		msg := append([]byte("vetrolog.recovery.challenge.v1"), 0, 0, 0, byte(len(challenge)))
		return ed25519.Sign(key, append(msg, challenge...))
	}
	grants := []protocol.WrappedGrant{fresh.grant(vault, 1, protocol.GranteeDevice, fresh.session.Device.ID)}

	_, wrong, _ := ed25519.GenerateKey(rand.Reader)
	if err := w.keys.RecoveryComplete(ctx, fresh.p(), protocol.RecoveryCompleteRequest{
		ChallengeID: ch.ChallengeID, Signature: sign(wrong, ch.Challenge), Grants: grants,
	}); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("wrong recovery key: %v", err)
	}
	// The challenge was spent by the failed attempt.
	if err := w.keys.RecoveryComplete(ctx, fresh.p(), protocol.RecoveryCompleteRequest{
		ChallengeID: ch.ChallengeID, Signature: sign(recoveryAuth, ch.Challenge), Grants: grants,
	}); code(err) != protocol.CodeInvalidRequest {
		t.Fatalf("reused challenge: %v", err)
	}

	ch, _ = w.keys.RecoveryChallenge(ctx, fresh.p())
	if err := w.keys.RecoveryComplete(ctx, fresh.p(), protocol.RecoveryCompleteRequest{
		ChallengeID: ch.ChallengeID, Signature: sign(recoveryAuth, ch.Challenge), Grants: grants,
	}); err != nil {
		t.Fatal(err)
	}
	if fresh.p().DeviceStatus != protocol.DeviceActive {
		t.Fatal("recovered device not active")
	}

	// Then rotate the recovery key (the user saw the old one used).
	newPub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := w.keys.RotateRecovery(ctx, fresh.p(), protocol.RecoveryRotateRequest{
		KEMPublicKey: randKey(protocol.EncPublicKeySize), AuthPublicKey: newPub,
		Grants: []protocol.WrappedGrant{fresh.grant(vault, 1, protocol.GranteeRecovery, fresh.session.User.ID)},
	}); err != nil {
		t.Fatal(err)
	}
	k, _ := w.keys.Keys(ctx, fresh.p())
	if k.RecoveryConfirmed {
		t.Fatal("new recovery key counted as confirmed")
	}
	if err := w.keys.ConfirmRecovery(ctx, fresh.p()); err != nil {
		t.Fatal(err)
	}
	if k, _ = w.keys.Keys(ctx, fresh.p()); !k.RecoveryConfirmed {
		t.Fatal("confirmation not recorded")
	}
	// The old recovery key no longer works.
	another := w.signIn("dee")
	ch, _ = w.keys.RecoveryChallenge(ctx, another.p())
	if err := w.keys.RecoveryComplete(ctx, another.p(), protocol.RecoveryCompleteRequest{
		ChallengeID: ch.ChallengeID, Signature: sign(recoveryAuth, ch.Challenge),
		Grants: []protocol.WrappedGrant{another.grant(vault, 1, protocol.GranteeDevice, another.session.Device.ID)},
	}); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("old recovery key after rotation: %v", err)
	}
}

// Signing out removes the device and its keys; once encryption is set up, a
// new device is never trusted on its own, even with no other device left.
func TestSignOutRemovesDeviceAndNoAutoTrustAfterSetup(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	laptop := w.signIn("bea")
	laptop.setup()
	p := laptop.p()
	if err := w.auth.SignOut(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := w.auth.Authenticate(ctx, "Bearer "+laptop.session.AccessToken); code(err) != protocol.CodeDeviceRevoked {
		t.Fatalf("signed-out device still authenticates: %v", err)
	}
	var grants int
	if err := w.pool.QueryRow(ctx, "SELECT count(*) FROM app.vault_key_grants WHERE grantee_type = 'device' AND grantee_id = $1",
		laptop.session.Device.ID).Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("grants left for a signed-out device: %d %v", grants, err)
	}

	again := w.signIn("bea")
	if again.session.Device.Status != protocol.DevicePending {
		t.Fatalf("new device after sign-out is %s, want pending (needs the recovery key)", again.session.Device.Status)
	}
	// Before setup, the first device of an account is still trusted.
	if first := w.signIn("cat"); first.session.Device.Status != protocol.DeviceActive {
		t.Fatalf("first device of a new account is %s", first.session.Device.Status)
	}
}
