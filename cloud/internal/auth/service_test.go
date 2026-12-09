package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/audit"
	"vetrolog/cloud/internal/testutil"
	"vetrolog/cloud/protocol"
)

const clientID = "desktop-client.apps.googleusercontent.com"

type env struct {
	t      *testing.T
	svc    *Service
	pool   *pgxpool.Pool
	google *testutil.FakeGoogle
	clock  time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testutil.Database(t)
	g := testutil.NewFakeGoogle(t)
	cfg := testutil.Config(t, clientID)
	svc := NewService(pool, cfg, NewGoogleVerifier(cfg.GoogleClientIDs, g.Issuer, g.JWKSURL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	e := &env{t: t, svc: svc, pool: pool, google: g, clock: time.Now()}
	svc.now = func() time.Time { return e.clock }
	return e
}

type device struct {
	reg  protocol.DeviceRegistration
	sign ed25519.PrivateKey
}

func newDevice(name string) device {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enc := make([]byte, protocol.EncPublicKeySize)
	_, _ = rand.Read(enc)
	return device{
		reg:  protocol.DeviceRegistration{Name: name, Platform: "darwin", Surface: protocol.SurfaceDesktop, EncPublicKey: enc, SignPublicKey: pub},
		sign: priv,
	}
}

func (e *env) signIn(sub string, d device) (*protocol.Session, error) {
	ctx := context.Background()
	n, err := e.svc.Nonce(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.svc.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
		IDToken: e.google.IDToken(e.t, sub, clientID, n.Nonce, nil),
		NonceID: n.NonceID,
		Device:  d.reg,
	})
}

func (e *env) refresh(token string, d device) (*protocol.Session, error) {
	ts := e.clock.Unix()
	sig := ed25519.Sign(d.sign, protocol.RefreshSignaturePayload(token, ts))
	return e.svc.Refresh(context.Background(), token, base64.StdEncoding.EncodeToString(sig), strconv.FormatInt(ts, 10))
}

func code(err error) string {
	var ae *Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	if err == nil {
		return ""
	}
	return "internal: " + err.Error()
}

func TestSignInRefreshMeSignOut(t *testing.T) {
	e := newEnv(t)
	laptop := newDevice("MacBook")
	s1, err := e.signIn("alice", laptop)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Device.Status != protocol.DeviceActive || s1.User.Email != "alice@example.com" {
		t.Fatalf("first device: %+v / %+v", s1.Device, s1.User)
	}
	if s1.Device.Fingerprint != protocol.DeviceFingerprint(laptop.reg.EncPublicKey, laptop.reg.SignPublicKey) {
		t.Fatal("fingerprint differs from the client's computation")
	}

	p, err := e.svc.Authenticate(context.Background(), "Bearer "+s1.AccessToken)
	if err != nil || p.UserID != s1.User.ID || p.DeviceID != s1.Device.ID {
		t.Fatalf("authenticate: %+v %v", p, err)
	}
	if me, err := e.svc.Me(context.Background(), p); err != nil || me.User.ID != s1.User.ID {
		t.Fatalf("me: %+v %v", me, err)
	}

	e.clock = e.clock.Add(time.Minute)
	s2, err := e.refresh(s1.RefreshToken, laptop)
	if err != nil {
		t.Fatal(err)
	}
	if s2.RefreshToken == s1.RefreshToken || s2.User.ID != s1.User.ID {
		t.Fatal("refresh did not rotate")
	}

	if err := e.svc.SignOut(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.refresh(s2.RefreshToken, laptop); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("refresh after sign-out: %v", err)
	}
}

func TestSecondDeviceWaitsForApproval(t *testing.T) {
	e := newEnv(t)
	if _, err := e.signIn("bob", newDevice("Laptop")); err != nil {
		t.Fatal(err)
	}
	s, err := e.signIn("bob", newDevice("Desktop"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Device.Status != protocol.DevicePending {
		t.Fatalf("second device status %s, want pending", s.Device.Status)
	}
}

func TestNonceIsSingleUseAndBound(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n, _ := e.svc.Nonce(ctx)
	req := protocol.GoogleSignInRequest{IDToken: e.google.IDToken(t, "carol", clientID, n.Nonce, nil), NonceID: n.NonceID, Device: newDevice("A").reg}
	if _, err := e.svc.SignInWithGoogle(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Device = newDevice("B").reg
	if _, err := e.svc.SignInWithGoogle(ctx, req); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("replayed nonce: %v", err)
	}

	n2, _ := e.svc.Nonce(ctx)
	other, _ := e.svc.Nonce(ctx)
	req = protocol.GoogleSignInRequest{IDToken: e.google.IDToken(t, "carol", clientID, other.Nonce, nil), NonceID: n2.NonceID, Device: newDevice("C").reg}
	if _, err := e.svc.SignInWithGoogle(ctx, req); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("token with another nonce: %v", err)
	}

	n3, _ := e.svc.Nonce(ctx)
	e.clock = e.clock.Add(nonceTTL + time.Second)
	req = protocol.GoogleSignInRequest{IDToken: e.google.IDToken(t, "carol", clientID, n3.Nonce, nil), NonceID: n3.NonceID, Device: newDevice("D").reg}
	if _, err := e.svc.SignInWithGoogle(ctx, req); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("expired nonce: %v", err)
	}
}

func TestIDTokenChecks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	try := func(aud string, extra map[string]any) error {
		n, _ := e.svc.Nonce(ctx)
		_, err := e.svc.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
			IDToken: e.google.IDToken(t, "dave", aud, n.Nonce, extra), NonceID: n.NonceID, Device: newDevice("X").reg,
		})
		return err
	}
	if err := try("someone-elses-app", nil); code(err) != protocol.CodeUnauthorized {
		t.Errorf("wrong audience: %v", err)
	}
	if err := try(clientID, map[string]any{"email_verified": false}); code(err) != protocol.CodeUnauthorized {
		t.Errorf("unverified email: %v", err)
	}
	if err := try(clientID, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}); code(err) != protocol.CodeUnauthorized {
		t.Errorf("expired token: %v", err)
	}
	if err := try(clientID, map[string]any{"iss": "https://evil.example"}); code(err) != protocol.CodeUnauthorized {
		t.Errorf("wrong issuer: %v", err)
	}
	bad := newDevice("Y")
	bad.reg.SignPublicKey = bad.reg.SignPublicKey[:10]
	n, _ := e.svc.Nonce(ctx)
	if _, err := e.svc.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
		IDToken: e.google.IDToken(t, "dave", clientID, n.Nonce, nil), NonceID: n.NonceID, Device: bad.reg,
	}); code(err) != protocol.CodeInvalidRequest {
		t.Errorf("bad device key: %v", err)
	}
}

func TestSignupsClosedKeepsExistingUsers(t *testing.T) {
	e := newEnv(t)
	if _, err := e.signIn("erin", newDevice("A")); err != nil {
		t.Fatal(err)
	}
	e.svc.cfg.SignupsOpen = false
	if _, err := e.signIn("frank", newDevice("B")); code(err) != protocol.CodeSignupsClosed {
		t.Fatalf("new user while closed: %v", err)
	}
	if _, err := e.signIn("erin", newDevice("C")); err != nil {
		t.Fatalf("existing user while closed: %v", err)
	}
}

func TestRefreshNeedsTheDeviceKey(t *testing.T) {
	e := newEnv(t)
	d := newDevice("A")
	s, _ := e.signIn("gina", d)
	thief := newDevice("thief")
	if _, err := e.refresh(s.RefreshToken, thief); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("other key: %v", err)
	}
	// Old signature time.
	ts := e.clock.Add(-10 * time.Minute).Unix()
	sig := ed25519.Sign(d.sign, protocol.RefreshSignaturePayload(s.RefreshToken, ts))
	if _, err := e.svc.Refresh(context.Background(), s.RefreshToken, base64.StdEncoding.EncodeToString(sig), strconv.FormatInt(ts, 10)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("stale signature: %v", err)
	}
	// Failed attempts did not spend or revoke the token.
	if _, err := e.refresh(s.RefreshToken, d); err != nil {
		t.Fatalf("real device after failed attempts: %v", err)
	}
}

func TestRefreshReuse(t *testing.T) {
	e := newEnv(t)
	d := newDevice("A")
	s1, _ := e.signIn("hana", d)
	s2, err := e.refresh(s1.RefreshToken, d)
	if err != nil {
		t.Fatal(err)
	}
	// The other VetroLog window, a moment later: not theft.
	e.clock = e.clock.Add(5 * time.Second)
	if _, err := e.refresh(s1.RefreshToken, d); code(err) != protocol.CodeRefreshInProgress {
		t.Fatalf("reuse within grace: %v", err)
	}
	if _, err := e.refresh(s2.RefreshToken, d); err != nil {
		t.Fatalf("current token after a benign race: %v", err)
	}
	// Much later: theft. The whole sign-in is revoked.
	e.clock = e.clock.Add(time.Hour)
	if _, err := e.refresh(s1.RefreshToken, d); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("reuse after grace: %v", err)
	}
	var revoked, total int
	_ = e.pool.QueryRow(context.Background(), "SELECT count(*) FILTER (WHERE revoked_at IS NOT NULL OR used_at IS NOT NULL), count(*) FROM app.refresh_tokens").Scan(&revoked, &total)
	if revoked != total {
		t.Fatalf("%d of %d tokens still usable after theft", total-revoked, total)
	}
}

func TestRevokedDeviceAndBadTokens(t *testing.T) {
	e := newEnv(t)
	d := newDevice("A")
	s, _ := e.signIn("ivan", d)
	if _, err := e.svc.Authenticate(context.Background(), "Bearer "+s.AccessToken); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), "UPDATE app.devices SET status = 'revoked' WHERE id = $1", s.Device.ID); err != nil {
		t.Fatal(err)
	}
	e.svc.ForgetDevice(s.Device.ID)
	if _, err := e.svc.Authenticate(context.Background(), "Bearer "+s.AccessToken); code(err) != protocol.CodeDeviceRevoked {
		t.Fatalf("revoked device token: %v", err)
	}
	if _, err := e.refresh(s.RefreshToken, d); code(err) != protocol.CodeDeviceRevoked {
		t.Fatalf("revoked device refresh: %v", err)
	}
	if _, err := e.svc.Authenticate(context.Background(), "Bearer garbage"); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("garbage token: %v", err)
	}
	if _, err := e.refresh(s.RefreshToken+"x", d); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("malformed refresh token: %v", err)
	}
}

func TestAccessTokenExpiry(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	tok := NewTokens(key, []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, time.Minute)
	raw, _, err := tok.Issue("u", "d", "f", time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tok.Verify(raw); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired: %v", err)
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	forged, _, _ := NewTokens(other, nil, time.Minute).Issue("u", "d", "f", time.Now())
	if _, err := tok.Verify(forged); err == nil {
		t.Fatal("token from another key accepted")
	}
	// Key rotation: tokens from the previous key still verify.
	rotated := NewTokens(other, []ed25519.PublicKey{other.Public().(ed25519.PublicKey), key.Public().(ed25519.PublicKey)}, time.Minute)
	old, _, _ := tok.Issue("u", "d", "f", time.Now())
	if _, err := rotated.Verify(old); err != nil {
		t.Fatalf("previous key after rotation: %v", err)
	}
}

func TestAuditChainVerifies(t *testing.T) {
	e := newEnv(t)
	d := newDevice("A")
	s, _ := e.signIn("judy", d)
	p, _ := e.svc.Authenticate(context.Background(), "Bearer "+s.AccessToken)
	_ = e.svc.SignOut(context.Background(), p)

	rows, err := e.pool.Query(context.Background(), `SELECT at, coalesce(user_id::text, ''), coalesce(device_id::text, ''), action, target, prev_hash, hash
		FROM app.audit_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	prev := make([]byte, 32)
	n := 0
	for rows.Next() {
		var at time.Time
		var ev audit.Event
		var p, h []byte
		if err := rows.Scan(&at, &ev.UserID, &ev.DeviceID, &ev.Action, &ev.Target, &p, &h); err != nil {
			t.Fatal(err)
		}
		if string(p) != string(prev) || string(audit.Hash(p, at, ev)) != string(h) {
			t.Fatalf("audit chain broken at event %d (%s)", n, ev.Action)
		}
		prev = h
		n++
	}
	if n != 3 { // created, signed_in, signed_out
		t.Fatalf("%d audit events, want 3", n)
	}
}
