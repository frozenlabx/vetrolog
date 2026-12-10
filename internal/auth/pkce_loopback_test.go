package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGoogleRecording stubs Google and records token-exchange forms.
func fakeGoogleRecording(t *testing.T) func() []url.Values {
	t.Helper()
	var mu sync.Mutex
	var forms []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			mu.Lock()
			forms = append(forms, r.PostForm)
			mu.Unlock()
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
	return func() []url.Values {
		mu.Lock()
		defer mu.Unlock()
		return append([]url.Values(nil), forms...)
	}
}

func newDesktopClientService(t *testing.T) *Service {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_GOOGLE_CLIENT_ID", "web-cid")
	t.Setenv("VETROLOG_GOOGLE_CLIENT_SECRET", "web-secret")
	t.Setenv("VETROLOG_GOOGLE_DESKTOP_CLIENT_ID", "desktop-cid")
	t.Setenv("VETROLOG_GOOGLE_DESKTOP_CLIENT_SECRET", "desktop-secret")
	s := NewService(8787)
	s.SetCustomSessionFileForTest(filepath.Join(t.TempDir(), "session.json"))
	return s
}

func authParams(t *testing.T, s *Service) url.Values {
	t.Helper()
	authURL, _, err := s.GenerateAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestPKCEVerifierMatchesChallenge(t *testing.T) {
	forms := fakeGoogleRecording(t)
	s, _ := newHookedService(t, 8787) // Web application client
	q := authParams(t, s)
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("no PKCE in auth URL: %v", q)
	}
	if q.Get("access_type") != "" {
		t.Fatal("offline access requested but refresh tokens are not used")
	}
	if got := q.Get("redirect_uri"); got != "http://localhost:8787/api/auth/google/callback" {
		t.Fatalf("Web client redirect = %s", got)
	}
	if _, err := s.HandleCallback("code", q.Get("state")); err != nil {
		t.Fatal(err)
	}
	f := forms()
	if len(f) != 1 {
		t.Fatalf("%d token requests", len(f))
	}
	sum := sha256.Sum256([]byte(f[0].Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Fatal("code_verifier does not match code_challenge")
	}
	if f[0].Get("redirect_uri") != q.Get("redirect_uri") {
		t.Fatal("token exchange redirect_uri differs from the authorization request")
	}
}

func TestDesktopClientUsesOwnLoopbackListener(t *testing.T) {
	forms := fakeGoogleRecording(t)
	s := newDesktopClientService(t)
	if !s.UsesLoopback() {
		t.Fatal("Desktop app client not detected")
	}
	if err := s.StartCallbackServer(); err != nil {
		t.Fatal(err)
	}
	if s.callbackServer != nil {
		t.Fatal("fixed-port callback server started for a Desktop app client")
	}

	q1, q2 := authParams(t, s), authParams(t, s)
	if q1.Get("client_id") != "desktop-cid" {
		t.Fatalf("client_id = %s", q1.Get("client_id"))
	}
	r1, r2 := q1.Get("redirect_uri"), q2.Get("redirect_uri")
	if !strings.HasPrefix(r1, "http://127.0.0.1:") || !strings.HasSuffix(r1, "/callback") || r1 == r2 {
		t.Fatalf("redirects %s, %s: want distinct 127.0.0.1 ports", r1, r2)
	}

	resp, err := http.Get(r1 + "?code=c&state=" + url.QueryEscape(q1.Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Signed In Successfully") {
		t.Fatalf("callback = %d: %s", resp.StatusCode, body)
	}
	if u := s.GetCurrentUser(); u == nil || u.ID != "user-1" {
		t.Fatalf("not signed in: %+v", u)
	}
	if f := forms(); len(f) != 1 || f[0].Get("redirect_uri") != r1 || f[0].Get("client_secret") != "desktop-secret" {
		t.Fatalf("token exchange = %v", f)
	}

	// The listener stops after its sign-in.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c := http.Client{Timeout: 200 * time.Millisecond}
		resp, err := c.Get(r1 + "?code=c&state=x")
		if err != nil {
			break
		}
		resp.Body.Close()
		if time.Now().After(deadline) {
			t.Fatal("sign-in listener still running after the sign-in completed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCancelledSignInShowsFriendlyPage(t *testing.T) {
	fakeGoogleRecording(t)
	s := newDesktopClientService(t)
	q := authParams(t, s)
	resp, err := http.Get(q.Get("redirect_uri") + "?error=access_denied&state=" + url.QueryEscape(q.Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "Sign-in was cancelled") {
		t.Fatalf("page = %s", body)
	}
	// The cancelled sign-in cannot be completed later.
	if _, err := s.HandleCallback("code", q.Get("state")); err == nil {
		t.Fatal("cancelled sign-in completed")
	}
	if s.GetCurrentUser() != nil {
		t.Fatal("signed in after cancel")
	}
}

func TestFailedCallbackDoesNotLeakDetails(t *testing.T) {
	s, _ := newHookedService(t, 8787)
	w := httptest.NewRecorder()
	s.ServeCallback(w, httptest.NewRequest("GET", "/api/auth/google/callback?code=c&state=bogus", nil))
	if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "state token") {
		t.Fatalf("failed callback = %d: %s", w.Code, w.Body)
	}
}

func TestStrayRequestDoesNotStopSignInListener(t *testing.T) {
	fakeGoogleRecording(t)
	s := newDesktopClientService(t)
	q := authParams(t, s)
	redirect := q.Get("redirect_uri")
	resp, err := http.Get(redirect + "?code=c&state=someone-else")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	time.Sleep(100 * time.Millisecond)
	resp, err = http.Get(redirect + "?code=c&state=" + url.QueryEscape(q.Get("state")))
	if err != nil {
		t.Fatalf("listener stopped by a stray request: %v", err)
	}
	resp.Body.Close()
	if s.GetCurrentUser() == nil {
		t.Fatal("real sign-in did not complete")
	}
}

// A sign-in started for VetroLog Cloud carries the nonce to Google and hands
// the ID token to the hook; an ordinary sign-in has no nonce and no hook call.
func TestCloudSignInHandsOverIDToken(t *testing.T) {
	fakeGoogleRecording(t)
	s := newDesktopClientService(t)
	got := make(chan [2]string, 2)
	s.SetOnIDToken(func(idToken, nonce string) { got <- [2]string{idToken, nonce} })

	signIn := func(authURL string) {
		t.Helper()
		u, _ := url.Parse(authURL)
		q := u.Query()
		resp, err := http.Get(q.Get("redirect_uri") + "?code=c&state=" + url.QueryEscape(q.Get("state")))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	if q := authParams(t, s); q.Has("nonce") {
		t.Fatal("ordinary sign-in sent a nonce")
	}
	plain, _, _ := s.GenerateAuthURL()
	signIn(plain)
	if _, _, err := s.GenerateCloudAuthURL(""); err == nil {
		t.Fatal("cloud sign-in without a nonce accepted")
	}
	cloudURL, _, err := s.GenerateCloudAuthURL("n-123")
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(cloudURL); u.Query().Get("nonce") != "n-123" {
		t.Fatalf("nonce missing from %s", cloudURL)
	}
	signIn(cloudURL)
	select {
	case v := <-got:
		if v != [2]string{"it", "n-123"} {
			t.Fatalf("hook got %v", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hook not called")
	}
	select {
	case v := <-got:
		t.Fatalf("hook called for the ordinary sign-in too: %v", v)
	case <-time.After(100 * time.Millisecond):
	}
}
