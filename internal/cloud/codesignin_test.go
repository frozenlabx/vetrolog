package cloud

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vetrolog/cloud/cloudtest"
	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/api"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSignInWithCode(t *testing.T) {
	srv := cloudtest.Start(t)
	ctx := context.Background()

	a := newClient(t, srv, filepath.Join(t.TempDir(), "a"))
	info, err := a.svc.BeginCodeSignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st := a.svc.Status()
	if !st.SigningIn || st.CodeSignIn == nil || st.CodeSignIn.UserCode != info.UserCode || !strings.HasPrefix(info.VerificationURL, "https://") {
		t.Fatalf("status while waiting: %+v", st)
	}
	time.Sleep(1200 * time.Millisecond) // a poll or two while nothing happened
	if a.svc.Status().SignedIn {
		t.Fatal("signed in before the code was entered")
	}
	srv.EnterCode(t, info.UserCode, "dee", true)
	waitFor(t, "sign-in with a code", func() bool { return a.svc.Status().SignedIn })
	st = a.svc.Status()
	if st.User.Email != "dee@example.com" || st.Device.Status != protocol.DeviceActive || st.SigningIn || st.CodeSignIn != nil {
		t.Fatalf("after sign-in: %+v", st)
	}
	rk, err := a.svc.SetupEncryption(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.svc.ConfirmRecoveryKey(ctx, rk); err != nil {
		t.Fatal(err)
	}

	// The same rules as signing in in the browser: a second device waits for
	// approval.
	b := newClient(t, srv, filepath.Join(t.TempDir(), "b"))
	info, err = b.svc.BeginCodeSignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	srv.EnterCode(t, info.UserCode, "dee", true)
	waitFor(t, "second device", func() bool { return b.svc.Status().SignedIn })
	if b.svc.Status().Device.Status != protocol.DevicePending {
		t.Fatal("second device trusted without approval")
	}

	// Saying no in the browser ends it with a message.
	c := newClient(t, srv, filepath.Join(t.TempDir(), "c"))
	info, _ = c.svc.BeginCodeSignIn(ctx)
	srv.EnterCode(t, info.UserCode, "dee", false)
	waitFor(t, "denied sign-in to end", func() bool { return !c.svc.Status().SigningIn })
	if st := c.svc.Status(); st.SignedIn || !strings.Contains(st.Error, "cancelled") {
		t.Fatalf("after denial: %+v", st)
	}

	// Cancelled here: entering the code later signs nothing in.
	d := newClient(t, srv, filepath.Join(t.TempDir(), "d"))
	info, _ = d.svc.BeginCodeSignIn(ctx)
	d.svc.CancelSignIn()
	if d.svc.Status().SigningIn {
		t.Fatal("still signing in after cancel")
	}
	srv.EnterCode(t, info.UserCode, "dee", true)
	time.Sleep(2500 * time.Millisecond)
	if d.svc.Status().SignedIn {
		t.Fatal("cancelled sign-in completed")
	}

	// Only the app holding the handle can finish a sign-in, and only once.
	if _, err := a.svc.api.DeviceSignInPoll(ctx, "not-a-handle"); !api.IsCode(err, protocol.CodeDeviceSignInExpired) {
		t.Fatalf("unknown handle: %v", err)
	}
	a.svc.mu.Lock()
	dk, _ := a.svc.deviceKeysLocked()
	a.svc.mu.Unlock()
	start, err := a.svc.api.DeviceSignInStart(ctx, a.svc.registration(dk))
	if err != nil {
		t.Fatal(err)
	}
	srv.EnterCode(t, start.UserCode, "dee", true)
	var sess *protocol.Session
	waitFor(t, "session", func() bool {
		res, err := a.svc.api.DeviceSignInPoll(ctx, start.Handle)
		if err != nil {
			t.Fatal(err)
		}
		sess = res.Session
		return sess != nil
	})
	time.Sleep(50 * time.Millisecond)
	if res, err := a.svc.api.DeviceSignInPoll(ctx, start.Handle); err == nil || res.Session != nil {
		t.Fatal("handle reused after the sign-in finished")
	}
}
