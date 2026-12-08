package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"strings"
	"sync"
	"time"
)

// Google endpoints are variables so tests can point them at a fake.
var (
	googleAuthEndpoint     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenEndpoint    = "https://oauth2.googleapis.com/token"
	googleUserInfoEndpoint = "https://www.googleapis.com/oauth2/v3/userinfo"
)

// callbackServerTTL is how long the desktop callback listener stays open for a
// sign-in. It matches the lifetime of a state token.
const callbackServerTTL = 10 * time.Minute

// ErrInvalidState is returned when a callback carries a state token no
// running VetroLog process issued, or one that expired or was already used.
var ErrInvalidState = errors.New("invalid or expired oauth state token")

// InvalidStateHelp explains ErrInvalidState to the user on the callback page.
const InvalidStateHelp = "This sign-in link has expired or was already used. Please sign in again from VetroLog."

// pendingState is a sign-in this process started.
type pendingState struct {
	createdAt   time.Time
	redirectURI string
}

// Service coordinates Google OAuth 2.0 flow and local user session persistence
type Service struct {
	port              int
	clientID          string
	clientSecret      string
	redirectURI       string // default redirect: http://localhost:<port>/api/auth/google/callback
	currentUser       *UserProfile
	states            map[string]pendingState
	customSessionFile string
	httpClient        *http.Client
	callbackServer    *http.Server
	callbackTimer     *time.Timer
	handoffPort       int // private port of the running callback server; 0 if none
	directPort        int // port Google redirects this process's sign-ins to; 0 = default port
	altPorts          []int
	acceptedPorts     map[int]bool // cache of googleAcceptsPort results
	onLoginSuccess    func(profile *UserProfile)
	mu                sync.RWMutex
}

var (
	// DefaultClientID is the fallback Google OAuth Client ID baked into production release builds via ldflags
	DefaultClientID = ""
	// DefaultClientSecret is the fallback Google OAuth Client Secret baked into production release builds via ldflags
	DefaultClientSecret = ""
)

// NewService initializes the authentication service
func NewService(port int) *Service {
	clientID := os.Getenv("VETROLOG_GOOGLE_CLIENT_ID")
	if clientID == "" {
		clientID = DefaultClientID
	}
	clientSecret := os.Getenv("VETROLOG_GOOGLE_CLIENT_SECRET")
	if clientSecret == "" {
		clientSecret = DefaultClientSecret
	}
	redirectURI := fmt.Sprintf("http://localhost:%d/api/auth/google/callback", port)

	s := &Service{
		port:          port,
		clientID:      clientID,
		clientSecret:  clientSecret,
		redirectURI:   redirectURI,
		states:        make(map[string]pendingState),
		altPorts:      defaultAltPorts,
		acceptedPorts: map[int]bool{},
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}

	// Auto-load existing saved session on startup
	s.loadStoredSession()
	return s
}

// SetOnLoginSuccess sets a hook called after successful OAuth login
func (s *Service) SetOnLoginSuccess(fn func(profile *UserProfile)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onLoginSuccess = fn
}

// StartCallbackServer starts receiving the Google OAuth callback for a
// desktop sign-in. It always listens on a private loopback port, recorded for
// each sign-in so another VetroLog process that receives Google's redirect on
// the shared port can forward the browser here, and also on the shared port
// itself when it is free. It stops after a successful sign-in, or after
// callbackServerTTL.
func (s *Service) StartCallbackServer() error {
	s.mu.Lock()
	if s.callbackServer != nil {
		// Already listening for an earlier attempt: keep it open for this one too.
		if s.callbackTimer != nil {
			s.callbackTimer.Reset(callbackServerTTL)
		}
		s.mu.Unlock()
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/google/callback", func(w http.ResponseWriter, r *http.Request) {
		profile, handled := s.CompleteCallback(w, r)
		if handled {
			return
		}

		s.mu.RLock()
		onSuccess := s.onLoginSuccess
		s.mu.RUnlock()
		if onSuccess != nil {
			onSuccess(profile)
		}
		WriteSuccessPage(w)

		// Signed in: free the ports.
		go s.StopCallbackServer()
	})

	privateLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("failed to start the sign-in listener: %w", err)
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.callbackServer = srv
	s.handoffPort = privateLn.Addr().(*net.TCPAddr).Port
	s.directPort = 0
	s.callbackTimer = time.AfterFunc(callbackServerTTL, s.StopCallbackServer)
	s.mu.Unlock()

	serve := func(ln net.Listener) {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[Auth] Callback server error: %v", err)
		}
	}
	go serve(privateLn)

	// Have Google redirect straight to this process, so the sign-in does not
	// depend on any other program. Use the default port if it is free;
	// otherwise (e.g. the VS Code extension's daemon, possibly an older
	// version, holds it) the first free alternative port that the OAuth
	// client accepts as a redirect.
	if ln, port := s.listenDirect(); ln != nil {
		s.mu.Lock()
		s.directPort = port
		s.mu.Unlock()
		go serve(ln)
		return nil
	}

	// Last resort: redirect to the default port; the VetroLog process there
	// forwards the browser to the private port (see handoff.go).
	log.Printf("[Auth] Port %d is in use and no alternative callback port is available; relying on forwarding to port %d", s.port, s.handoffPort)
	return nil
}

// defaultAltPorts are tried when the default callback port is taken. Each must
// be registered as a redirect URI (http://localhost:<port>/api/auth/google/callback)
// on the OAuth client; unregistered ones are detected and skipped.
var defaultAltPorts = []int{8788, 8789}

// listenDirect binds the default callback port, or else the first free
// alternative port that Google accepts for this client.
func (s *Service) listenDirect() (net.Listener, int) {
	if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.port)); err == nil {
		return ln, s.port
	}
	for _, p := range s.altPorts {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		if s.googleAcceptsPort(p) {
			return ln, p
		}
		_ = ln.Close()
	}
	return nil, 0
}

// googleAcceptsPort asks Google's authorization endpoint whether this OAuth
// client accepts http://localhost:<port>/... as a redirect URI. Google answers
// an unregistered redirect with a redirect to its error page; a registered
// one goes on to the account chooser. Anything unexpected counts as "no", so
// sign-in never sends the user to a redirect_uri_mismatch page.
func (s *Service) googleAcceptsPort(port int) bool {
	s.mu.RLock()
	accepted, known := s.acceptedPorts[port]
	clientID := s.clientID
	s.mu.RUnlock()
	if known {
		return accepted
	}

	params := url.Values{}
	params.Set("client_id", clientID)
	params.Set("redirect_uri", fmt.Sprintf("http://localhost:%d/api/auth/google/callback", port))
	params.Set("response_type", "code")
	params.Set("scope", "openid email profile")
	params.Set("state", "port-check")
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	accepted = false
	if resp, err := client.Get(googleAuthEndpoint + "?" + params.Encode()); err == nil {
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		accepted = resp.StatusCode == http.StatusFound && loc != "" &&
			!strings.Contains(loc, "/oauth/error") && !strings.Contains(loc, "authError")
	}

	s.mu.Lock()
	s.acceptedPorts[port] = accepted
	s.mu.Unlock()
	return accepted
}

// StopCallbackServer shuts down the callback listeners and frees the ports.
func (s *Service) StopCallbackServer() {
	s.mu.Lock()
	srv := s.callbackServer
	s.callbackServer = nil
	s.handoffPort = 0
	s.directPort = 0
	if s.callbackTimer != nil {
		s.callbackTimer.Stop()
		s.callbackTimer = nil
	}
	s.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

// WriteSuccessPage renders the browser page shown after signing in.
func WriteSuccessPage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(successPageHTML))
}

const successPageHTML = `<!DOCTYPE html>
<html>
<head>
  <meta charset="utf-8">
  <title>VetroLog — Authentication Successful</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; background: #0B0F19; color: #F1F5F9; display: flex; align-items: center; justify-content: center; height: 100vh; margin: 0; }
    .card { background: #131B2E; border: 1px solid #1E293B; border-radius: 16px; padding: 36px; text-align: center; max-width: 400px; box-shadow: 0 20px 25px -5px rgba(0, 0, 0, 0.5); }
    .icon { font-size: 48px; margin-bottom: 16px; }
    h1 { font-size: 20px; font-weight: 600; margin: 0 0 8px 0; color: #38BDF8; }
    p { font-size: 13px; color: #94A3B8; margin: 0 0 20px 0; line-height: 1.5; }
    .btn { display: inline-block; background: #0284C7; color: white; padding: 10px 24px; border-radius: 8px; text-decoration: none; font-size: 13px; font-weight: 500; }
  </style>
</head>
<body>
  <div class="card">
    <div class="icon">✨</div>
    <h1>Signed In Successfully</h1>
    <p>Your Google account has been connected to VetroLog. You can now close this tab and return to the application.</p>
    <a href="javascript:window.close()" class="btn">Close Window</a>
  </div>
  <script>
    if (window.opener) {
      window.opener.postMessage({ type: 'vetrolog:auth_success' }, '*');
    }
    setTimeout(() => { try { window.close(); } catch(e){} }, 2000);
  </script>
</body>
</html>`

// WriteFailurePage renders the browser page shown when a sign-in callback fails.
func WriteFailurePage(w http.ResponseWriter, err error) {
	msg := "Something went wrong while signing in. Please try again from VetroLog."
	if errors.Is(err, ErrInvalidState) {
		msg = InvalidStateHelp
	}
	log.Printf("[Auth] Sign-in failed: %v", err)
	writeResultPage(w, http.StatusUnauthorized, "Sign-in failed", msg)
}

func writeResultPage(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>VetroLog — %s</title></head>`+
		`<body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;background:#0B0F19;color:#F1F5F9;text-align:center;padding:50px;">`+
		`<h2>%s</h2><p style="max-width:520px;margin:0 auto;color:#94A3B8;line-height:1.5">%s</p></body></html>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(msg))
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

// SetAltPortsForTest replaces the alternative callback ports, so tests in
// other packages never bind real ports or contact Google.
func (s *Service) SetAltPortsForTest(ports []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.altPorts = ports
}

// IsConfigured returns true if Google OAuth credentials are set
func (s *Service) IsConfigured() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clientID != "" && s.clientSecret != ""
}

// GetStatus returns the active authentication state. While signed out it
// re-reads the shared session file, so a sign-in completed by another VetroLog
// process (desktop app or VS Code daemon) is picked up.
func (s *Service) GetStatus() AuthStatus {
	s.mu.RLock()
	user := s.currentUser
	s.mu.RUnlock()
	if user == nil {
		s.loadStoredSession()
		s.mu.RLock()
		user = s.currentUser
		s.mu.RUnlock()
	}
	return AuthStatus{IsAuthenticated: user != nil, User: user}
}

// GetCurrentUser returns the active user profile or nil
func (s *Service) GetCurrentUser() *UserProfile {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentUser
}

// GenerateAuthURL creates a Google OAuth 2.0 authorization URL with a unique state
func (s *Service) GenerateAuthURL() (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.clientID == "" || s.clientSecret == "" {
		return "", "", errors.New("google oauth credentials not configured")
	}

	stateBytes := make([]byte, 16)
	if _, err := rand.Read(stateBytes); err != nil {
		return "", "", fmt.Errorf("failed to generate state: %w", err)
	}
	state := hex.EncodeToString(stateBytes)

	// Clean up stale states (> 10 minutes)
	now := time.Now()
	for k, p := range s.states {
		if now.Sub(p.createdAt) > 10*time.Minute {
			delete(s.states, k)
		}
	}
	redirectURI := s.redirectURI
	if s.directPort != 0 {
		redirectURI = fmt.Sprintf("http://localhost:%d/api/auth/google/callback", s.directPort)
	}
	s.states[state] = pendingState{createdAt: now, redirectURI: redirectURI}

	// Record where this process receives the callback, so whichever VetroLog
	// process gets Google's redirect can forward the browser here.
	callbackPort := s.port
	if s.handoffPort != 0 {
		callbackPort = s.handoffPort
	}
	s.registerPendingLocked(state, callbackPort)

	params := url.Values{}
	params.Set("client_id", s.clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", "openid email profile")
	params.Set("state", state)
	params.Set("access_type", "offline")
	params.Set("prompt", "select_account")

	authURL := fmt.Sprintf("%s?%s", googleAuthEndpoint, params.Encode())
	return authURL, state, nil
}

// HandleCallback processes the redirect from Google OAuth
func (s *Service) HandleCallback(code string, state string) (*UserProfile, error) {
	s.mu.Lock()
	// Validate and delete state token
	pending, exists := s.states[state]
	if !exists || time.Since(pending.createdAt) > 10*time.Minute {
		s.mu.Unlock()
		return nil, ErrInvalidState
	}
	delete(s.states, state)
	s.removePendingLocked(state)
	clientID := s.clientID
	clientSecret := s.clientSecret
	// The token request must repeat the redirect URI this sign-in used.
	redirectURI := pending.redirectURI
	s.mu.Unlock()

	// 1. Exchange code for access token
	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")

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
