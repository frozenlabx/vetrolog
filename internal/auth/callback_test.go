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
	"strings"
	"testing"
	"time"
)

// freePort returns a loopback port that is free right now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func portFree(port int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// isolatedService builds a configured service whose session file is private
// to the test (HOME is redirected so the real ~/.vetrolog is never read).
func isolatedService(t *testing.T, port int, sessionFile string) *Service {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_GOOGLE_CLIENT_ID", "test-client")
	t.Setenv("VETROLOG_GOOGLE_CLIENT_SECRET", "test-secret")
	s := NewService(port)
	s.SetCustomSessionFileForTest(sessionFile)
	return s
}

func TestStartCallbackServerReportsBusyPort(t *testing.T) {
	// Something else (here: a stand-in for the VS Code daemon) holds the port.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busy.Addr().(*net.TCPAddr).Port
	s := isolatedService(t, port, filepath.Join(t.TempDir(), "session.json"))

	err = s.StartCallbackServer()
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("StartCallbackServer on a busy port = %v, want an 'already in use' error", err)
	}

	// Once the port is free, a retry must actually listen (no stale state).
	busy.Close()
	if err := s.StartCallbackServer(); err != nil {
		t.Fatalf("StartCallbackServer after the port freed: %v", err)
	}
	defer s.StopCallbackServer()
	if portFree(port) {
		t.Fatal("callback server reported success but is not listening")
	}
}

func TestCallbackForForeignStateExplainsCause(t *testing.T) {
	port := freePort(t)
	s := isolatedService(t, port, filepath.Join(t.TempDir(), "session.json"))
	if err := s.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	defer s.StopCallbackServer()

	// A state issued by another VetroLog process is unknown here.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=x&state=issued-elsewhere", port))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "VS Code extension") {
		t.Fatalf("callback = %d %s, want 401 with the explanation", resp.StatusCode, body)
	}
	if portFree(port) {
		t.Fatal("listener closed after a failed callback; the user could not retry")
	}
}

// fakeGoogle serves the token and userinfo endpoints.
func fakeGoogle(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			if r.Form.Get("code") != "good-code" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]string{"sub": "123", "email": "user@example.com", "name": "Test User"})
		}
	}))
	t.Cleanup(srv.Close)
	oldTok, oldInfo := googleTokenEndpoint, googleUserInfoEndpoint
	googleTokenEndpoint, googleUserInfoEndpoint = srv.URL+"/token", srv.URL+"/userinfo"
	t.Cleanup(func() { googleTokenEndpoint, googleUserInfoEndpoint = oldTok, oldInfo })
}

func TestDesktopSignInCompletesAndFreesPort(t *testing.T) {
	fakeGoogle(t)
	port := freePort(t)
	s := isolatedService(t, port, filepath.Join(t.TempDir(), "session.json"))

	if err := s.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	authURL, state, err := s.GenerateAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	if got := u.Query().Get("redirect_uri"); got != fmt.Sprintf("http://localhost:%d/api/auth/google/callback", port) {
		t.Fatalf("redirect_uri = %q", got)
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=good-code&state=%s", port, state))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", resp.StatusCode)
	}
	if st := s.GetStatus(); !st.IsAuthenticated || st.User.Email != "user@example.com" {
		t.Fatalf("status after sign-in = %+v", st)
	}

	deadline := time.Now().Add(5 * time.Second)
	for !portFree(port) {
		if time.Now().After(deadline) {
			t.Fatal("callback port still held after a successful sign-in")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSignInIsSharedBetweenProcesses(t *testing.T) {
	session := filepath.Join(t.TempDir(), "session.json")
	desktop := isolatedService(t, freePort(t), session)
	if desktop.GetStatus().IsAuthenticated {
		t.Fatal("unexpectedly signed in")
	}

	// The VS Code daemon (another process, same session file) signs in.
	daemon := NewService(freePort(t))
	daemon.SetCustomSessionFileForTest(session)
	if err := daemon.SaveSessionForTest(&UserProfile{ID: "123", Email: "user@example.com"}); err != nil {
		t.Fatal(err)
	}

	if st := desktop.GetStatus(); !st.IsAuthenticated || st.User.Email != "user@example.com" {
		t.Fatalf("desktop status after the daemon signed in = %+v, want signed in", st)
	}
}
