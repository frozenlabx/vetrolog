package cloud

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"vetrolog/cloud/cloudtest"
	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/crypto"
	"vetrolog/internal/secretstore"
)

// client is one app install (its own secrets directory) against srv.
type client struct {
	t     *testing.T
	srv   *cloudtest.Server
	svc   *Service
	nonce string
}

func newClient(t *testing.T, srv *cloudtest.Server, dir string) *client {
	t.Helper()
	store, err := secretstore.NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, srv: srv}
	c.svc, err = New(Options{
		APIURL: srv.URL, AppVersion: "v1.7.0", Surface: protocol.SurfaceDesktop, Secrets: store,
		SignInURL: func(nonce string) (string, error) {
			c.nonce = nonce
			return "https://accounts.google.com/o/oauth2/v2/auth?nonce=" + nonce, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *client) signIn(sub string) Status {
	c.t.Helper()
	ctx := context.Background()
	if _, err := c.svc.BeginSignIn(ctx); err != nil {
		c.t.Fatal(err)
	}
	if !c.svc.Status().SigningIn {
		c.t.Fatal("not signing in")
	}
	if err := c.svc.CompleteSignIn(ctx, c.srv.IDToken(c.t, sub, c.nonce), c.nonce); err != nil {
		c.t.Fatal(err)
	}
	return c.svc.Status()
}

func mustRefresh(t *testing.T, s *Service) Status {
	t.Helper()
	st, err := s.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// sameKey checks two devices hold the same vault key.
func sameKey(t *testing.T, a, b *Service) {
	t.Helper()
	a.mu.Lock()
	v := a.keys.Vaults[0]
	a.mu.Unlock()
	ka, ok1 := a.VaultKey(v.ID, uint32(v.CurrentKeyVersion))
	kb, ok2 := b.VaultKey(v.ID, uint32(v.CurrentKeyVersion))
	if !ok1 || !ok2 {
		t.Fatalf("missing vault key: %v %v", ok1, ok2)
	}
	ref := crypto.ItemRef{VaultID: v.ID, ItemID: "i1", ItemType: "connection"}
	env, err := crypto.SealItem(ka, ref, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := crypto.OpenItem(kb, ref, env); err != nil || string(got) != "secret" {
		t.Fatalf("other device cannot open: %q %v", got, err)
	}
}

func TestCloudEndToEnd(t *testing.T) {
	srv := cloudtest.Start(t)
	ctx := context.Background()

	// First device: active, sets up encryption.
	laptop := newClient(t, srv, t.TempDir())
	st := laptop.signIn("ann")
	if !st.SignedIn || st.Device.Status != protocol.DeviceActive || st.SetupDone || st.User.Email != "ann@example.com" {
		t.Fatalf("after first sign-in: %+v", st)
	}
	rk, err := laptop.svc.SetupEncryption(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rk, "VLRK-") {
		t.Fatalf("recovery key %q", rk)
	}
	if st = laptop.svc.Status(); !st.SetupDone || st.RecoveryConfirmed || !st.Unlocked {
		t.Fatalf("after setup: %+v", st)
	}
	if _, err := laptop.svc.SetupEncryption(ctx); !errors.Is(err, ErrAlreadySetUp) {
		t.Fatalf("second setup: %v", err)
	}
	other, _ := crypto.NewRecoveryKey()
	if err := laptop.svc.ConfirmRecoveryKey(ctx, other.String()); err == nil {
		t.Fatal("confirmed a different recovery key")
	}
	if err := laptop.svc.ConfirmRecoveryKey(ctx, strings.ToLower(rk)); err != nil {
		t.Fatal(err)
	}
	if !laptop.svc.Status().RecoveryConfirmed {
		t.Fatal("recovery not confirmed")
	}

	// Second device: waits; approved after comparing fingerprints.
	desktop := newClient(t, srv, t.TempDir())
	st = desktop.signIn("ann")
	if st.Device.Status != protocol.DevicePending || st.Unlocked || st.Device.Fingerprint == "" {
		t.Fatalf("second device: %+v", st)
	}
	if _, err := desktop.svc.SetupEncryption(ctx); !errors.Is(err, ErrNotApproved) && !errors.Is(err, ErrAlreadySetUp) {
		t.Fatalf("setup from pending device: %v", err)
	}
	devs, err := laptop.svc.ListDevices(ctx)
	if err != nil || len(devs) != 2 || devs[0].Status != protocol.DevicePending || devs[0].Fingerprint != st.Device.Fingerprint {
		t.Fatalf("devices seen by laptop: %+v %v (want pending %s first)", devs, err, st.Device.Fingerprint)
	}
	if err := laptop.svc.ApproveDevice(ctx, st.Device.ID, "123456 123456 123456"); err == nil {
		t.Fatal("approved with a wrong fingerprint")
	}
	if err := laptop.svc.ApproveDevice(ctx, st.Device.ID, strings.ReplaceAll(st.Device.Fingerprint, " ", "")); err != nil {
		t.Fatal(err)
	}
	if st = mustRefresh(t, desktop.svc); st.Device.Status != protocol.DeviceActive || !st.Unlocked {
		t.Fatalf("approved device: %+v", st)
	}
	sameKey(t, laptop.svc, desktop.svc)
	checkClientSideVerification(t, desktop.svc)
	if err := desktop.svc.RenameDevice(ctx, st.Device.ID, " Office iMac "); err != nil {
		t.Fatal(err)
	}
	if st = desktop.svc.Status(); st.Device.Name != "Office iMac" {
		t.Fatalf("rename: %q", st.Device.Name)
	}

	// Third device: gets in with the recovery key, then rotates it.
	spare := newClient(t, srv, t.TempDir())
	spare.signIn("ann")
	if err := spare.svc.RecoverWithKey(ctx, other.String()); !errors.Is(err, ErrWrongRecovery) {
		t.Fatalf("recover with a wrong key: %v", err)
	}
	if err := spare.svc.RecoverWithKey(ctx, rk); err != nil {
		t.Fatal(err)
	}
	if st = spare.svc.Status(); st.Device.Status != protocol.DeviceActive || !st.Unlocked {
		t.Fatalf("recovered device: %+v", st)
	}
	sameKey(t, laptop.svc, spare.svc)
	rk2, err := spare.svc.RotateRecoveryKey(ctx)
	if err != nil || rk2 == rk {
		t.Fatalf("rotate: %v", err)
	}
	if err := spare.svc.ConfirmRecoveryKey(ctx, rk); err == nil {
		t.Fatal("old recovery key still accepted")
	}
	if err := spare.svc.ConfirmRecoveryKey(ctx, rk2); err != nil {
		t.Fatal(err)
	}

	// Revoking a device signs it out.
	rotate, err := laptop.svc.RevokeDevice(ctx, st.Device.ID)
	if err != nil || !rotate || !laptop.svc.Status().RotationPending {
		t.Fatalf("revoke: %v %v", rotate, err)
	}
	if _, err := spare.svc.Refresh(ctx); err == nil {
		t.Fatal("revoked device still works")
	}
	if spare.svc.Status().SignedIn {
		t.Fatal("revoked device still signed in")
	}

	// Signing out forgets the device; signing back in is a new device.
	before := laptop.svc.Status().Device.Fingerprint
	if err := laptop.svc.SignOut(ctx); err != nil || laptop.svc.Status().SignedIn {
		t.Fatalf("sign out: %v", err)
	}
	st = laptop.signIn("ann")
	if st.Device.Status != protocol.DevicePending || st.Device.Fingerprint == before {
		t.Fatalf("after signing back in: %+v", st.Device)
	}
}

// Two VetroLog processes (the desktop app and the VS Code daemon) share one
// session; refreshing at the same time must not sign either out.
func TestTwoProcessesShareSession(t *testing.T) {
	srv := cloudtest.Start(t)
	dir := t.TempDir()
	app := newClient(t, srv, dir)
	app.signIn("bob")
	daemon := newClient(t, srv, dir)
	if !daemon.svc.Status().SignedIn {
		t.Fatal("second process does not see the session")
	}
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, c := range []*client{app, daemon} {
			c.svc.mu.Lock()
			c.svc.access = "" // force a refresh
			c.svc.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = c.svc.Refresh(context.Background())
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v / %v", round, errs[0], errs[1])
		}
	}
	if !app.svc.Status().SignedIn || !daemon.svc.Status().SignedIn {
		t.Fatal("signed out by a refresh race")
	}
}

func TestNotConfigured(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Available() || s.Status().Available {
		t.Fatal("available without a URL")
	}
	if _, err := s.BeginSignIn(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Fatal(err)
	}
}

// checkClientSideVerification plays a malicious server: grants that don't
// verify, or that come from a device whose keys changed, are not used.
func checkClientSideVerification(t *testing.T, s *Service) {
	t.Helper()
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	genuine := s.keys
	unwrapWith := func(k protocol.Keys) bool {
		s.keys = &k
		s.vaultKeys = map[string]map[uint32]crypto.VaultKey{}
		s.unwrapLocked(ctx)
		return len(s.vaultKeys) > 0
	}
	copyKeys := func() protocol.Keys {
		k := *genuine
		k.Grants = append([]protocol.WrappedGrant(nil), genuine.Grants...)
		k.Devices = append([]protocol.DevicePublic(nil), genuine.Devices...)
		return k
	}

	if !unwrapWith(copyKeys()) {
		t.Fatal("genuine grants not used")
	}
	forged := copyKeys()
	forged.Grants[0].Signature = append([]byte(nil), forged.Grants[0].Signature...)
	forged.Grants[0].Signature[0] ^= 1
	if unwrapWith(forged) {
		t.Fatal("used a grant with a bad signature")
	}
	// The server swaps the approving device's keys for its own and re-signs
	// the grant: only the pinned fingerprint catches it.
	swapped := copyKeys()
	fake, _ := crypto.NewDeviceKeys()
	for i := range swapped.Devices {
		if swapped.Devices[i].ID == swapped.Grants[0].GrantedBy {
			swapped.Devices[i].SignPublicKey = fake.SignPublic()
			swapped.Devices[i].EncPublicKey = fake.EncPublic()
		}
	}
	g := &swapped.Grants[0]
	g.Signature = crypto.SignGrant(fake.Sign, crypto.Grant{VaultID: g.VaultID, KeyVersion: uint32(g.KeyVersion),
		GranteeType: g.GranteeType, GranteeID: g.GranteeID}, g.WrappedKey)
	if unwrapWith(swapped) {
		t.Fatal("used a grant from a device whose key changed")
	}
	// A pending device can't vouch for keys.
	pendingSigner := copyKeys()
	for i := range pendingSigner.Devices {
		if pendingSigner.Devices[i].ID == pendingSigner.Grants[0].GrantedBy {
			pendingSigner.Devices[i].Status = protocol.DevicePending
		}
	}
	if unwrapWith(pendingSigner) {
		t.Fatal("used a grant signed by a pending device")
	}
	if !unwrapWith(copyKeys()) {
		t.Fatal("genuine grants not used after the checks")
	}
}
