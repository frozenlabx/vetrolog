package auth

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	s.altPorts = nil // tests opt in to alternative ports explicitly
	return s
}

// daemonOn runs a stand-in for the VS Code extension's VetroLog daemon on
// port: it serves the shared callback route with CompleteCallback, like
// internal/web does. It has no Google credentials, as with a local build.
func daemonOn(t *testing.T, port int, sessionFile string) *Service {
	t.Helper()
	t.Setenv("VETROLOG_GOOGLE_CLIENT_ID", "")
	t.Setenv("VETROLOG_GOOGLE_CLIENT_SECRET", "")
	d := NewService(port)
	d.SetCustomSessionFileForTest(sessionFile)

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/google/callback", func(w http.ResponseWriter, r *http.Request) {
		if _, handled := d.CompleteCallback(w, r); !handled {
			WriteSuccessPage(w)
		}
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return d
}

// browserGet follows redirects like a browser and returns the final page.
func browserGet(t *testing.T, rawURL string) (int, string, []string) {
	t.Helper()
	var hops []string
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		hops = append(hops, req.URL.Host)
		if len(via) > 5 {
			return fmt.Errorf("redirect loop")
		}
		return nil
	}}
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), hops
}

func TestDesktopSignInWorksWhileDaemonHoldsSharedPort(t *testing.T) {
	tokenRequests := fakeGoogle(t)
	session := filepath.Join(t.TempDir(), "session.json")
	port := freePort(t)
	daemonOn(t, port, session) // the VS Code daemon owns the shared port

	desktop := isolatedService(t, port, session)
	if err := desktop.StartCallbackServer(); err != nil {
		t.Fatalf("StartCallbackServer with the shared port busy: %v", err)
	}
	defer desktop.StopCallbackServer()
	authURL, state, err := desktop.GenerateAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	redirectURI := u.Query().Get("redirect_uri")
	if want := fmt.Sprintf("http://localhost:%d/api/auth/google/callback", port); redirectURI != want {
		t.Fatalf("redirect_uri = %q, want %q", redirectURI, want)
	}

	// Google sends the browser to the shared port, i.e. to the daemon.
	status, body, hops := browserGet(t, fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=good-code&state=%s&scope=email", port, state))
	if status != http.StatusOK || !strings.Contains(body, "Signed In Successfully") {
		t.Fatalf("browser ended on %d:\n%s", status, body)
	}
	if len(hops) != 1 {
		t.Fatalf("redirects = %v, want exactly one hop to the desktop app", hops)
	}
	if st := desktop.GetStatus(); !st.IsAuthenticated || st.User.Email != "user@example.com" {
		t.Fatalf("desktop status = %+v, want signed in", st)
	}
	if got := tokenRequests(); len(got) != 1 || got[0] != redirectURI {
		t.Fatalf("token exchanges = %v, want one, by the desktop app, with redirect_uri %q", got, redirectURI)
	}

	// The record is gone: replaying the same callback cannot sign in again.
	status, body, _ = browserGet(t, fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=good-code&state=%s", port, state))
	if status == http.StatusOK || !strings.Contains(body, "expired or was already used") {
		t.Fatalf("replayed callback = %d %s", status, body)
	}
}

func TestDesktopSignInCancelledWhileDaemonHoldsSharedPort(t *testing.T) {
	session := filepath.Join(t.TempDir(), "session.json")
	port := freePort(t)
	daemonOn(t, port, session)
	desktop := isolatedService(t, port, session)
	if err := desktop.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	defer desktop.StopCallbackServer()
	_, state, _ := desktop.GenerateAuthURL()

	status, body, hops := browserGet(t, fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?error=access_denied&state=%s", port, state))
	if status != http.StatusOK || !strings.Contains(body, "Sign-in cancelled") || len(hops) != 1 {
		t.Fatalf("cancel = %d hops=%v %s", status, hops, body)
	}
	if desktop.ownsState(state) {
		t.Error("cancelled state still accepted by the desktop app")
	}
}

func TestUnknownStateIsNotForwarded(t *testing.T) {
	session := filepath.Join(t.TempDir(), "session.json")
	port := freePort(t)
	d := daemonOn(t, port, session)

	// A record that points back at the daemon itself must not loop.
	d.mu.Lock()
	d.registerPendingLocked(strings.Repeat("a", 32), port)
	d.mu.Unlock()

	// A well-formed record outside the pending directory must never be read
	// through a crafted state such as "../planted".
	planted := fmt.Sprintf(`{"port":%d,"createdAt":%q}`, freePort(t), time.Now().Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(filepath.Dir(session), "planted.json"), []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, state := range []string{"nope", "../planted", strings.Repeat("b", 32), strings.Repeat("a", 32)} {
		status, body, hops := browserGet(t, fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?code=x&state=%s", port, url.QueryEscape(state)))
		if status != http.StatusUnauthorized || !strings.Contains(body, "Sign-in failed") || len(hops) > 1 {
			t.Errorf("state %q: %d hops=%v", state, status, hops)
		}
	}
}

func TestStartCallbackServerSucceedsWithSharedPortBusy(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := isolatedService(t, busy.Addr().(*net.TCPAddr).Port, filepath.Join(t.TempDir(), "session.json"))
	if err := s.StartCallbackServer(); err != nil {
		t.Fatalf("StartCallbackServer = %v, want success via the private port", err)
	}
	private := s.handoffPort
	if private == 0 || portFree(private) {
		t.Fatal("private callback port not listening")
	}
	s.StopCallbackServer()
	if !portFree(private) {
		t.Fatal("private port still held after StopCallbackServer")
	}
}

// fakeGoogle serves the token and userinfo endpoints.
func fakeGoogle(t *testing.T, acceptedRedirectPorts ...int) (tokenRequests func() []string) {
	t.Helper()
	var mu sync.Mutex
	var redirects []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			// Like Google: unregistered redirect URIs go to the error page.
			ru, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
			for _, p := range acceptedRedirectPorts {
				if ru != nil && ru.Port() == fmt.Sprint(p) {
					http.Redirect(w, r, "https://accounts.google.com/v3/signin/identifier?x=1", http.StatusFound)
					return
				}
			}
			http.Redirect(w, r, "https://accounts.google.com/signin/oauth/error?authError=redirect_uri_mismatch", http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			mu.Lock()
			redirects = append(redirects, r.Form.Get("redirect_uri"))
			mu.Unlock()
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
	oldAuth, oldTok, oldInfo := googleAuthEndpoint, googleTokenEndpoint, googleUserInfoEndpoint
	googleAuthEndpoint, googleTokenEndpoint, googleUserInfoEndpoint = srv.URL+"/auth", srv.URL+"/token", srv.URL+"/userinfo"
	t.Cleanup(func() { googleAuthEndpoint, googleTokenEndpoint, googleUserInfoEndpoint = oldAuth, oldTok, oldInfo })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), redirects...)
	}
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

// oldDaemonOn stands in for a VetroLog daemon from before forwarding existed
// (v1.6.1 and older): it rejects every sign-in it did not start, with the
// exact text users reported.
func oldDaemonOn(t *testing.T, port int) (hits func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		http.Error(w, "Authentication failed: invalid or expired oauth state token", http.StatusUnauthorized)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// The reported bug: the VS Code extension runs an older VetroLog on the
// default port, which cannot forward. The desktop app must still sign in.
func TestDesktopSignInWorksWhileOldDaemonHoldsDefaultPort(t *testing.T) {
	alt := freePort(t)
	tokenRequests := fakeGoogle(t, alt) // the OAuth client accepts the alternative port
	session := filepath.Join(t.TempDir(), "session.json")
	defaultPort := freePort(t)
	oldDaemonHits := oldDaemonOn(t, defaultPort)

	desktop := isolatedService(t, defaultPort, session)
	unregistered := freePort(t)
	desktop.altPorts = []int{unregistered, alt} // the first one is not registered with Google
	if err := desktop.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	defer desktop.StopCallbackServer()

	authURL, state, err := desktop.GenerateAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	redirectURI := u.Query().Get("redirect_uri")
	if want := fmt.Sprintf("http://localhost:%d/api/auth/google/callback", alt); redirectURI != want {
		t.Fatalf("redirect_uri = %q, want the registered alternative port %q", redirectURI, want)
	}

	// Google redirects the browser to redirect_uri (localhost, as Google does).
	status, body, hops := browserGet(t, fmt.Sprintf("%s?code=good-code&state=%s&iss=https://accounts.google.com&prompt=none", redirectURI, state))
	if status != http.StatusOK || !strings.Contains(body, "Signed In Successfully") || len(hops) != 0 {
		t.Fatalf("browser ended on %d (hops %v):\n%s", status, hops, body)
	}
	if !desktop.GetStatus().IsAuthenticated {
		t.Fatal("desktop app not signed in")
	}
	if got := tokenRequests(); len(got) != 1 || got[0] != redirectURI {
		t.Fatalf("token exchanges = %v, want one with redirect_uri %q", got, redirectURI)
	}
	if n := oldDaemonHits(); n != 0 {
		t.Fatalf("old daemon received %d requests; the sign-in must not touch it", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !portFree(alt) {
		if time.Now().After(deadline) {
			t.Fatal("alternative port still held after sign-in")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// If no alternative port is registered with Google, the desktop app never
// sends the user to a redirect_uri_mismatch page: it keeps the default
// redirect, and a current daemon on that port forwards the browser.
func TestUnregisteredAltPortsFallBackToForwarding(t *testing.T) {
	fakeGoogle(t) // no alternative port is registered
	session := filepath.Join(t.TempDir(), "session.json")
	defaultPort := freePort(t)
	daemonOn(t, defaultPort, session)

	desktop := isolatedService(t, defaultPort, session)
	desktop.altPorts = []int{freePort(t)}
	if err := desktop.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	defer desktop.StopCallbackServer()
	authURL, state, _ := desktop.GenerateAuthURL()
	u, _ := url.Parse(authURL)
	if want := fmt.Sprintf("http://localhost:%d/api/auth/google/callback", defaultPort); u.Query().Get("redirect_uri") != want {
		t.Fatalf("redirect_uri = %q, want the default %q", u.Query().Get("redirect_uri"), want)
	}
	status, body, _ := browserGet(t, fmt.Sprintf("http://localhost:%d/api/auth/google/callback?code=good-code&state=%s", defaultPort, state))
	if status != http.StatusOK || !strings.Contains(body, "Signed In Successfully") || !desktop.GetStatus().IsAuthenticated {
		t.Fatalf("fallback sign-in failed: %d\n%s", status, body)
	}
}

func TestGoogleAcceptsPortIsCachedAndStrict(t *testing.T) {
	ok := freePort(t)
	fakeGoogle(t, ok)
	s := isolatedService(t, freePort(t), filepath.Join(t.TempDir(), "session.json"))
	if !s.googleAcceptsPort(ok) || s.googleAcceptsPort(ok+1) {
		t.Fatal("port acceptance misreported")
	}
	// An unreachable endpoint counts as "not accepted".
	googleAuthEndpoint = "http://127.0.0.1:1/auth"
	if s.googleAcceptsPort(ok + 2) {
		t.Fatal("unreachable Google treated as accepting the port")
	}
	if !s.googleAcceptsPort(ok) {
		t.Fatal("cached result lost")
	}
}
