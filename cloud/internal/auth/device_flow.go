package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"vetrolog/cloud/protocol"
)

// Sign-in with a code (RFC 8628 against Google, run by this server): the app
// shows a code, the user enters it at google.com/device on any browser, and
// the app polls this server, which polls Google. The ID token goes from
// Google to this server directly, never through the app, so no nonce is
// needed. Pending sign-ins live in memory (one API instance), so polling
// never touches the database.

const (
	maxPendingDeviceSignIns = 1000
)

var (
	errDeviceSignInOff = fail(http.StatusNotFound, protocol.CodeDeviceSignInOff,
		"Signing in with a code isn't available on this server. Sign in with Google in your browser instead.")
	errDeviceSignInExpired = fail(http.StatusGone, protocol.CodeDeviceSignInExpired,
		"The code expired. Get a new one and try again.")
	errDeviceSignInDenied = fail(http.StatusForbidden, protocol.CodeDeviceSignInDenied,
		"Sign-in was cancelled in the browser.")
	errDeviceSignInBusy = fail(http.StatusServiceUnavailable, protocol.CodeInvalidRequest,
		"Too many sign-ins in progress. Try again in a minute.")
)

type pendingDeviceSignIn struct {
	deviceCode string
	reg        protocol.DeviceRegistration
	expires    time.Time
	interval   time.Duration
	nextPoll   time.Time
	polling    bool
}

type deviceFlow struct {
	mu      sync.Mutex
	pending map[string]*pendingDeviceSignIn // by sha256(handle)
	client  *http.Client
}

func handleKey(handle string) string {
	h := sha256.Sum256([]byte(handle))
	return string(h[:])
}

// StartDeviceSignIn asks Google for a code for the user to enter.
func (s *Service) StartDeviceSignIn(ctx context.Context, req protocol.DeviceSignInStartRequest) (*protocol.DeviceSignInStart, error) {
	if !s.cfg.DeviceSignIn() {
		return nil, errDeviceSignInOff
	}
	if err := validateDevice(&req.Device); err != nil {
		return nil, err
	}
	var res struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURL string `json:"verification_url"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
	}
	form := url.Values{"client_id": {s.cfg.GoogleDeviceClientID}, "scope": {"openid email profile"}}
	if err := s.postForm(ctx, s.cfg.GoogleDeviceCodeURL, form, &res); err != nil || res.DeviceCode == "" || res.UserCode == "" {
		s.log.Warn("google device code request failed", "error", err, "google_error", res.Error)
		return nil, fail(http.StatusBadGateway, protocol.CodeInvalidRequest, "Google didn't give a sign-in code. Try again in a moment.")
	}
	now := s.now()
	interval := max(time.Duration(res.Interval)*time.Second, s.cfg.DevicePollInterval)
	p := &pendingDeviceSignIn{
		deviceCode: res.DeviceCode, reg: req.Device,
		expires: now.Add(time.Duration(res.ExpiresIn) * time.Second), interval: interval, nextPoll: now.Add(interval),
	}
	if res.ExpiresIn <= 0 {
		p.expires = now.Add(10 * time.Minute)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	handle := base64.RawURLEncoding.EncodeToString(raw)

	f := &s.devFlow
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending == nil {
		f.pending = map[string]*pendingDeviceSignIn{}
	}
	for k, v := range f.pending {
		if now.After(v.expires) {
			delete(f.pending, k)
		}
	}
	if len(f.pending) >= maxPendingDeviceSignIns {
		return nil, errDeviceSignInBusy
	}
	f.pending[handleKey(handle)] = p
	verify := res.VerificationURL
	if verify == "" {
		verify = "https://www.google.com/device"
	}
	return &protocol.DeviceSignInStart{
		Handle: handle, UserCode: res.UserCode, VerificationURL: verify,
		ExpiresAt: p.expires, Interval: max(int(interval/time.Second), 1),
	}, nil
}

// PollDeviceSignIn finishes a sign-in with a code once the user entered it.
// Polled early or while another poll runs, it answers "pending" without
// asking Google.
func (s *Service) PollDeviceSignIn(ctx context.Context, handle string) (*protocol.DeviceSignInPoll, error) {
	if !s.cfg.DeviceSignIn() {
		return nil, errDeviceSignInOff
	}
	key := handleKey(handle)
	now := s.now()
	f := &s.devFlow
	f.mu.Lock()
	p := f.pending[key]
	switch {
	case p == nil:
		f.mu.Unlock()
		return nil, errDeviceSignInExpired
	case now.After(p.expires):
		delete(f.pending, key)
		f.mu.Unlock()
		return nil, errDeviceSignInExpired
	case p.polling || now.Before(p.nextPoll):
		f.mu.Unlock()
		return &protocol.DeviceSignInPoll{Pending: true}, nil
	}
	p.polling = true
	f.mu.Unlock()

	sess, pending, err := s.pollGoogle(ctx, p)

	f.mu.Lock()
	defer f.mu.Unlock()
	p.polling = false
	p.nextPoll = s.now().Add(p.interval)
	if pending {
		return &protocol.DeviceSignInPoll{Pending: true}, nil
	}
	delete(f.pending, key) // done, denied or failed: the handle is spent
	if err != nil {
		return nil, err
	}
	return &protocol.DeviceSignInPoll{Session: sess}, nil
}

func (s *Service) pollGoogle(ctx context.Context, p *pendingDeviceSignIn) (*protocol.Session, bool, error) {
	var res struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	form := url.Values{
		"client_id": {s.cfg.GoogleDeviceClientID}, "client_secret": {s.cfg.GoogleDeviceClientSecret},
		"device_code": {p.deviceCode}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	err := s.postForm(ctx, s.cfg.GoogleTokenURL, form, &res)
	switch res.Error {
	case "authorization_pending":
		return nil, true, nil
	case "slow_down":
		p.interval += max(s.cfg.DevicePollInterval, time.Second)
		return nil, true, nil
	case "access_denied":
		return nil, false, errDeviceSignInDenied
	case "expired_token":
		return nil, false, errDeviceSignInExpired
	}
	if err != nil || res.IDToken == "" {
		s.log.Warn("google device token request failed", "error", err, "google_error", res.Error)
		return nil, true, nil // transient: try again on the next poll
	}
	id, err := s.google.Verify(ctx, res.IDToken)
	if err != nil {
		s.log.Info("google id token (device flow) rejected", "error", err)
		return nil, false, fail(http.StatusUnauthorized, protocol.CodeUnauthorized, "Google sign-in could not be verified. Please try again.")
	}
	if !id.EmailVerified || id.Email == "" || id.Subject == "" {
		return nil, false, fail(http.StatusForbidden, protocol.CodeUnauthorized, "Your Google account's email address is not verified.")
	}
	sess, err := s.signIn(ctx, id, p.reg, nil)
	return sess, false, err
}

// postForm posts an OAuth form and decodes the JSON answer (also for error
// statuses, which carry {"error": ...}).
func (s *Service) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := s.devFlow.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 64<<10)).Decode(out); err != nil {
		return fmt.Errorf("google answered %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("google answered %d", resp.StatusCode)
	}
	return nil
}
