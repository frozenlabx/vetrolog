package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Google endpoints (variables so tests can point them at a fake).
var (
	googleAuthEndpoint     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenEndpoint    = "https://oauth2.googleapis.com/token"
	googleUserInfoEndpoint = "https://www.googleapis.com/oauth2/v3/userinfo"
)

// loginTimeout is how long a started sign-in waits for Google's redirect.
const loginTimeout = 10 * time.Minute

// pendingLogin is one sign-in started by GenerateAuthURL.
type pendingLogin struct {
	createdAt   time.Time
	verifier    string // PKCE code_verifier
	redirectURI string
	listener    *http.Server // loopback mode: this sign-in's own callback listener
	nonce       string       // set when the sign-in is for VetroLog Cloud
}

// Service coordinates Google OAuth 2.0 flow and local user session persistence.
//
// Two kinds of Google OAuth client are supported:
//   - "Desktop app" client (preferred): every sign-in listens on its own
//     random 127.0.0.1 port, so nothing else on the machine (another
//     VetroLog, the VS Code daemon) can be in the way.
//   - "Web application" client (older builds): the redirect goes to the one
//     registered address, http://localhost:<port>/api/auth/google/callback.
//
// Both use PKCE.
type Service struct {
	port              int
	clientID          string
	clientSecret      string
	loopback          bool // Desktop app client: per-sign-in random port
	redirectURI       string
	currentUser       *UserProfile
	states            map[string]*pendingLogin
	customSessionFile string
	httpClient        *http.Client
	callbackServer    *http.Server
	onLoginSuccess    func(profile *UserProfile)
	onIDToken         func(idToken, nonce string)
	mu                sync.RWMutex
}

var (
	// DefaultClientID is the fallback Google OAuth Client ID baked into production release builds via ldflags
	DefaultClientID = ""
	// DefaultClientSecret is the fallback Google OAuth Client Secret baked into production release builds via ldflags
	DefaultClientSecret = ""
	// DefaultDesktopClientID and DefaultDesktopClientSecret are a Google
	// "Desktop app" OAuth client, baked in via ldflags. When set they are
	// used instead of the Web client above. (A Desktop client's secret is
	// not confidential; Google requires it anyway.)
	DefaultDesktopClientID     = ""
	DefaultDesktopClientSecret = ""
)

// firstNonEmpty returns the first non-empty value.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// NewService initializes the authentication service
func NewService(port int) *Service {
	clientID := firstNonEmpty(os.Getenv("VETROLOG_GOOGLE_CLIENT_ID"), DefaultClientID)
	clientSecret := firstNonEmpty(os.Getenv("VETROLOG_GOOGLE_CLIENT_SECRET"), DefaultClientSecret)
	loopback := false
	if id := firstNonEmpty(os.Getenv("VETROLOG_GOOGLE_DESKTOP_CLIENT_ID"), DefaultDesktopClientID); id != "" {
		clientID = id
		clientSecret = firstNonEmpty(os.Getenv("VETROLOG_GOOGLE_DESKTOP_CLIENT_SECRET"), DefaultDesktopClientSecret)
		loopback = true
	}
	redirectURI := fmt.Sprintf("http://localhost:%d/api/auth/google/callback", port)

	s := &Service{
		port:         port,
		clientID:     clientID,
		clientSecret: clientSecret,
		loopback:     loopback,
		redirectURI:  redirectURI,
		states:       make(map[string]*pendingLogin),
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}

	// Auto-load existing saved session on startup
	s.loadStoredSession()
	return s
}

// SetOnLoginSuccess sets a hook called after every successful OAuth login,
// whichever route (callback server or web API) completed it
func (s *Service) SetOnLoginSuccess(fn func(profile *UserProfile)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onLoginSuccess = fn
}

// UsesLoopback reports whether sign-in uses a Desktop app client, where each
// sign-in has its own callback listener and StartCallbackServer is not needed.
func (s *Service) UsesLoopback() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loopback
}

// ServeCallback completes a sign-in from Google's redirect (?code=&state=,
// or ?error= when the user cancelled) and shows the result page.
func (s *Service) ServeCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	if e := q.Get("error"); e != "" {
		// Forget it; its listener (if any) stops after this response.
		s.forgetLogin(state)
		msg := "Sign-in was cancelled. You can close this tab and try again from VetroLog."
		if e != "access_denied" {
			msg = "Google could not complete the sign-in (" + e + "). You can close this tab and try again from VetroLog."
		}
		writeResultPage(w, http.StatusOK, "Sign-in not completed", msg, false)
		return
	}
	code := q.Get("code")
	if code == "" || state == "" {
		writeResultPage(w, http.StatusBadRequest, "Sign-in not completed", "This page was opened without a sign-in response. Start the sign-in again from VetroLog.", false)
		return
	}
	if _, err := s.HandleCallback(code, state); err != nil {
		log.Printf("[Auth] sign-in failed: %v", err)
		writeResultPage(w, http.StatusUnauthorized, "Sign-in failed", "VetroLog could not finish signing you in. Please try again from VetroLog.", false)
		return
	}
	writeResultPage(w, http.StatusOK, "Signed In Successfully", "Your Google account has been connected to VetroLog. You can now close this tab and return to the application.", true)
}

func writeResultPage(w http.ResponseWriter, status int, title, message string, success bool) {
	icon, color, script := "⚠️", "#F87171", ""
	if success {
		icon, color = "✨", "#38BDF8"
		script = `<script>
    if (window.opener) {
      window.opener.postMessage({ type: 'vetrolog:auth_success' }, '*');
    }
    setTimeout(() => { try { window.close(); } catch(e){} }, 2000);
  </script>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>VetroLog — %s</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; background: #0B0F19; color: #F1F5F9; display: flex; align-items: center; justify-content: center; height: 100vh; margin: 0; }
    .card { background: #131B2E; border: 1px solid #1E293B; border-radius: 16px; padding: 36px; text-align: center; max-width: 400px; box-shadow: 0 20px 25px -5px rgba(0, 0, 0, 0.5); }
    .icon { font-size: 48px; margin-bottom: 16px; }
    h1 { font-size: 20px; font-weight: 600; margin: 0 0 8px 0; color: %s; }
    p { font-size: 13px; color: #94A3B8; margin: 0 0 20px 0; line-height: 1.5; }
    .btn { display: inline-block; background: #0284C7; color: white; padding: 10px 24px; border-radius: 8px; text-decoration: none; font-size: 13px; font-weight: 500; }
  </style>
</head>
<body>
  <div class="card">
    <div class="icon">%s</div>
    <h1>%s</h1>
    <p>%s</p>
    <a href="javascript:window.close()" class="btn">Close Window</a>
  </div>
  %s
</body>
</html>`, html.EscapeString(title), color, icon, html.EscapeString(title), html.EscapeString(message), script)
}

// StartCallbackServer starts a background HTTP listener on 127.0.0.1:port to
// receive the Google OAuth callback (Web application client only).
func (s *Service) StartCallbackServer() error {
	s.mu.Lock()
	if s.loopback || s.callbackServer != nil {
		s.mu.Unlock()
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/google/callback", s.ServeCallback)

	srv := &http.Server{
		Addr:    fmt.Sprintf("127.0.0.1:%d", s.port),
		Handler: mux,
	}
	s.callbackServer = srv
	s.mu.Unlock()

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[Auth] Callback server error: %v", err)
		}
	}()

	return nil
}

// StopCallbackServer gracefully shuts down the callback HTTP listener
func (s *Service) StopCallbackServer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.callbackServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.callbackServer.Shutdown(ctx)
		s.callbackServer = nil
	}
}

// SaveSessionForTest forces saving a user profile for isolated testing
func (s *Service) SaveSessionForTest(user *UserProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.currentUser = user
	return s.saveSession(&SessionData{
		User:        user,
		AccessToken: "mock-test-token",
		SavedAt:     time.Now().Format(time.RFC3339),
	})
}

// SetCustomSessionFileForTest overrides session file path for isolated tests
func (s *Service) SetCustomSessionFileForTest(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.customSessionFile = path
}

// IsConfigured returns true if Google OAuth credentials are set
func (s *Service) IsConfigured() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clientID != "" && s.clientSecret != ""
}

// GetStatus returns the active authentication state
func (s *Service) GetStatus() AuthStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return AuthStatus{
		IsAuthenticated: s.currentUser != nil,
		User:            s.currentUser,
	}
}

// GetCurrentUser returns the active user profile or nil
func (s *Service) GetCurrentUser() *UserProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentUser
}

// GenerateAuthURL starts a sign-in: it returns the Google authorization URL
// and its state. With a Desktop app client it also starts this sign-in's
// callback listener on a random 127.0.0.1 port.
func (s *Service) GenerateAuthURL() (string, string, error) {
	return s.generateAuthURL("")
}

// GenerateCloudAuthURL starts a sign-in that also signs in to VetroLog
// Cloud: nonce (from the cloud API) goes into Google's ID token, which is
// handed to the SetOnIDToken hook after the sign-in completes.
func (s *Service) GenerateCloudAuthURL(nonce string) (string, string, error) {
	if nonce == "" {
		return "", "", errors.New("missing cloud nonce")
	}
	return s.generateAuthURL(nonce)
}

// SetOnIDToken sets the hook that receives Google's ID token after a sign-in
// started with GenerateCloudAuthURL.
func (s *Service) SetOnIDToken(fn func(idToken, nonce string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onIDToken = fn
}

func (s *Service) generateAuthURL(nonce string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.clientID == "" || s.clientSecret == "" {
		return "", "", errors.New("google oauth credentials not configured")
	}

	state, err := randomString(16)
	if err != nil {
		return "", "", fmt.Errorf("failed to generate state: %w", err)
	}
	verifier, err := randomString(32) // 43 base64url chars (RFC 7636 §4.1)
	if err != nil {
		return "", "", fmt.Errorf("failed to generate PKCE verifier: %w", err)
	}

	s.expireLoginsLocked()
	login := &pendingLogin{createdAt: time.Now(), verifier: verifier, redirectURI: s.redirectURI, nonce: nonce}
	if s.loopback {
		srv, redirectURI, err := s.startLoopbackLocked(state)
		if err != nil {
			return "", "", fmt.Errorf("could not start the sign-in listener: %w", err)
		}
		login.listener, login.redirectURI = srv, redirectURI
	}
	s.states[state] = login

	challenge := sha256.Sum256([]byte(verifier))
	params := url.Values{}
	params.Set("client_id", s.clientID)
	params.Set("redirect_uri", login.redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", "openid email profile")
	params.Set("state", state)
	params.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	params.Set("code_challenge_method", "S256")
	params.Set("prompt", "select_account")
	if nonce != "" {
		params.Set("nonce", nonce)
	}

	authURL := fmt.Sprintf("%s?%s", googleAuthEndpoint, params.Encode())
	return authURL, state, nil
}

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// startLoopbackLocked listens on a random 127.0.0.1 port for this sign-in's
// redirect. The listener stops after the sign-in completes or times out.
func (s *Service) startLoopbackLocked(state string) (*http.Server, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != state {
			// Not this sign-in's redirect: keep waiting for the real one.
			writeResultPage(w, http.StatusBadRequest, "Sign-in not completed", "This page was opened without a sign-in response. Start the sign-in again from VetroLog.", false)
			return
		}
		s.ServeCallback(w, r)
		// Stop listening once this sign-in is finished (or was cancelled).
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}()
	})
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[Auth] sign-in listener: %v", err)
		}
	}()
	time.AfterFunc(loginTimeout, func() { s.cancelLogin(state) })
	return srv, fmt.Sprintf("http://127.0.0.1:%d/callback", port), nil
}

// expireLoginsLocked forgets sign-ins older than loginTimeout.
func (s *Service) expireLoginsLocked() {
	for k, l := range s.states {
		if time.Since(l.createdAt) > loginTimeout {
			delete(s.states, k)
			closeListener(l)
		}
	}
}

// forgetLogin drops a started sign-in so it can no longer complete.
func (s *Service) forgetLogin(state string) *pendingLogin {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.states[state]
	delete(s.states, state)
	return l
}

// cancelLogin forgets a started sign-in and stops its listener (timeout).
func (s *Service) cancelLogin(state string) {
	if l := s.forgetLogin(state); l != nil {
		closeListener(l)
	}
}

func closeListener(l *pendingLogin) {
	if l.listener != nil {
		go func() { _ = l.listener.Close() }()
	}
}

// HandleCallback processes the redirect from Google OAuth
func (s *Service) HandleCallback(code string, state string) (*UserProfile, error) {
	s.mu.Lock()
	// Validate and consume the state: each sign-in completes at most once.
	login, exists := s.states[state]
	if !exists || time.Since(login.createdAt) > loginTimeout {
		s.mu.Unlock()
		return nil, errors.New("invalid or expired oauth state token")
	}
	delete(s.states, state)
	clientID := s.clientID
	clientSecret := s.clientSecret
	s.mu.Unlock()

	// 1. Exchange code for access token
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", login.redirectURI)
	form.Set("grant_type", "authorization_code")
	form.Set("code_verifier", login.verifier)

	resp, err := s.httpClient.PostForm(googleTokenEndpoint, form)
	if err != nil {
		return nil, fmt.Errorf("token exchange request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("token exchange failed (status %d): %s", resp.StatusCode, string(body))
	}

	var tokenRes struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tokenRes); err != nil {
		return nil, fmt.Errorf("failed to parse token response: %w", err)
	}

	// 2. Fetch user profile with access token
	req, err := http.NewRequest("GET", googleUserInfoEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tokenRes.AccessToken)

	userResp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch userinfo: %w", err)
	}
	defer userResp.Body.Close()

	userBody, _ := io.ReadAll(userResp.Body)
	if userResp.StatusCode >= 400 {
		return nil, fmt.Errorf("userinfo request failed: %s", string(userBody))
	}

	var rawUser struct {
		Sub        string `json:"sub"`
		Email      string `json:"email"`
		Name       string `json:"name"`
		Picture    string `json:"picture"`
		GivenName  string `json:"given_name"`
		FamilyName string `json:"family_name"`
	}
	if err := json.Unmarshal(userBody, &rawUser); err != nil {
		return nil, fmt.Errorf("failed to parse user profile: %w", err)
	}

	profile := &UserProfile{
		ID:         rawUser.Sub,
		Email:      rawUser.Email,
		Name:       rawUser.Name,
		Picture:    rawUser.Picture,
		GivenName:  rawUser.GivenName,
		FamilyName: rawUser.FamilyName,
		Provider:   "google",
		LoggedInAt: time.Now().Format(time.RFC3339),
	}

	s.mu.Lock()
	s.currentUser = profile
	s.mu.Unlock()

	_ = s.saveSession(&SessionData{
		User:        profile,
		AccessToken: tokenRes.AccessToken,
		SavedAt:     time.Now().Format(time.RFC3339),
	})

	s.mu.RLock()
	onSuccess := s.onLoginSuccess
	onIDToken := s.onIDToken
	s.mu.RUnlock()
	if onSuccess != nil {
		onSuccess(profile)
	}
	if login.nonce != "" && onIDToken != nil && tokenRes.IDToken != "" {
		go onIDToken(tokenRes.IDToken, login.nonce)
	}

	return profile, nil
}

// SignOut clears the active session both in memory and on disk
func (s *Service) SignOut() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.currentUser = nil
	file := s.getSessionFilePath()
	if _, err := os.Stat(file); err == nil {
		return os.Remove(file)
	}
	return nil
}

func (s *Service) getSessionFilePath() string {
	if s.customSessionFile != "" {
		return s.customSessionFile
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".vetrolog_session.json"
	}
	dir := filepath.Join(home, ".vetrolog")
	_ = os.MkdirAll(dir, 0755)
	return filepath.Join(dir, "session.json")
}

func (s *Service) saveSession(sess *SessionData) error {
	data, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.getSessionFilePath(), data, 0600)
}

func (s *Service) loadStoredSession() {
	s.mu.Lock()
	defer s.mu.Unlock()

	file := s.getSessionFilePath()
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}

	var sess SessionData
	if err := json.Unmarshal(data, &sess); err == nil && sess.User != nil && sess.User.ID != "" {
		s.currentUser = sess.User
	}
}
