package auth

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// fakeGoogle stubs Google's token and userinfo endpoints.
func fakeGoogle(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at", "id_token": "it"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]string{"sub": "user-1", "email": "a@example.com", "name": "A"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	oldTok, oldInfo := googleTokenEndpoint, googleUserInfoEndpoint
	googleTokenEndpoint, googleUserInfoEndpoint = srv.URL+"/token", srv.URL+"/userinfo"
	t.Cleanup(func() { googleTokenEndpoint, googleUserInfoEndpoint = oldTok, oldInfo })
}

func newHookedService(t *testing.T, port int) (*Service, *atomic.Int32) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_GOOGLE_CLIENT_ID", "cid")
	t.Setenv("VETROLOG_GOOGLE_CLIENT_SECRET", "secret")
	s := NewService(port)
	s.SetCustomSessionFileForTest(filepath.Join(t.TempDir(), "session.json"))
	var calls atomic.Int32
	s.SetOnLoginSuccess(func(p *UserProfile) {
		if p.ID != "user-1" {
			t.Errorf("hook got profile %+v", p)
		}
		calls.Add(1)
	})
	return s, &calls
}

func stateOf(t *testing.T, s *Service) string {
	t.Helper()
	authURL, _, err := s.GenerateAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	return u.Query().Get("state")
}

// The web API completes sign-in by calling HandleCallback directly.
func TestLoginHookRunsForDirectCallback(t *testing.T) {
	fakeGoogle(t)
	s, calls := newHookedService(t, 8787)
	if _, err := s.HandleCallback("code", stateOf(t, s)); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("hook ran %d times, want 1", n)
	}
	// A failed callback does not count as a sign-in.
	if _, err := s.HandleCallback("code", "unknown-state"); err == nil {
		t.Fatal("unknown state accepted")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("hook ran %d times after a failed callback", n)
	}
}

// The desktop app completes sign-in through its callback server.
func TestLoginHookRunsOnceForCallbackServer(t *testing.T) {
	fakeGoogle(t)
	ln := httptest.NewUnstartedServer(nil) // reserve a free port
	port := ln.Listener.Addr().(*net.TCPAddr).Port
	ln.Listener.Close()

	s, calls := newHookedService(t, port)
	if err := s.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	defer s.StopCallbackServer()

	var resp *http.Response
	var err error
	for i := 0; i < 50; i++ { // the server starts asynchronously
		resp, err = http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=c&state=%s", port, stateOf(t, s)))
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback = %d: %s", resp.StatusCode, body)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("hook ran %d times, want exactly 1", n)
	}
}
