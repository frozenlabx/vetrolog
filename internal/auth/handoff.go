package auth

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Several VetroLog processes can run at once (the desktop app, and the daemon
// the VS Code extension starts). They all use the same Google redirect URI,
// http://localhost:8787/api/auth/google/callback, but only one can listen on
// port 8787, and each knows only the sign-ins it started itself.
//
// So every sign-in is also recorded in a shared "pending" directory under
// ~/.vetrolog with the port its own process listens on. Whichever process
// receives Google's redirect completes the sign-in if it started it, and
// otherwise redirects the browser to the process that did. The receiving
// process needs no credentials and sees no tokens: it only forwards the
// browser, and the starting process exchanges the code as usual.

// forwardedParam marks a callback that was already forwarded once, so a stale
// record can never cause a redirect loop.
const forwardedParam = "vetrolog_fwd"

const pendingTTL = 10 * time.Minute

// stateRe matches the state tokens GenerateAuthURL creates; anything else is
// never used as a file name.
var stateRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

type pendingSignIn struct {
	Port      int       `json:"port"`
	CreatedAt time.Time `json:"createdAt"`
}

// pendingDir is shared by all VetroLog processes of the user (it sits next to
// the shared session file). Caller holds s.mu.
func (s *Service) pendingDirLocked() string {
	return filepath.Join(filepath.Dir(s.getSessionFilePath()), "oauth-pending")
}

// registerPendingLocked records that this process started the sign-in for
// state and receives its callback on port. Caller holds s.mu.
func (s *Service) registerPendingLocked(state string, port int) {
	dir := s.pendingDirLocked()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[Auth] cannot record pending sign-in: %v", err)
		return
	}
	// Drop records of abandoned sign-ins.
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > pendingTTL {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	data, _ := json.Marshal(pendingSignIn{Port: port, CreatedAt: time.Now()})
	tmp := filepath.Join(dir, state+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("[Auth] cannot record pending sign-in: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(dir, state+".json")); err != nil {
		_ = os.Remove(tmp)
		log.Printf("[Auth] cannot record pending sign-in: %v", err)
	}
}

// removePendingLocked deletes the record for state. Caller holds s.mu.
func (s *Service) removePendingLocked(state string) {
	if stateRe.MatchString(state) {
		_ = os.Remove(filepath.Join(s.pendingDirLocked(), state+".json"))
	}
}

// pendingPort returns the port of the process that started the sign-in for
// state, if another VetroLog process recorded it recently.
func (s *Service) pendingPort(state string) (int, bool) {
	if !stateRe.MatchString(state) {
		return 0, false
	}
	s.mu.RLock()
	path := filepath.Join(s.pendingDirLocked(), state+".json")
	s.mu.RUnlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var p pendingSignIn
	if json.Unmarshal(data, &p) != nil || p.Port <= 0 || p.Port > 65535 || time.Since(p.CreatedAt) > pendingTTL {
		return 0, false
	}
	return p.Port, true
}

func (s *Service) ownsState(state string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.states[state]
	return ok
}

// CompleteCallback handles Google's redirect to /api/auth/google/callback.
// If this process started the sign-in, it completes it and returns the
// profile; the caller then renders its success page. Otherwise, if another
// VetroLog process started it, the browser is redirected there. In every case
// except success the response is written here and handled is true.
func (s *Service) CompleteCallback(w http.ResponseWriter, r *http.Request) (profile *UserProfile, handled bool) {
	q := r.URL.Query()
	state := q.Get("state")

	if !s.ownsState(state) && q.Get(forwardedParam) == "" {
		if port, ok := s.pendingPort(state); ok {
			q.Set(forwardedParam, "1")
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%d/api/auth/google/callback?%s", port, q.Encode()), http.StatusFound)
			return nil, true
		}
	}

	if e := q.Get("error"); e != "" {
		// The user closed the Google page or declined access.
		s.mu.Lock()
		delete(s.states, state)
		s.removePendingLocked(state)
		s.mu.Unlock()
		writeResultPage(w, http.StatusOK, "Sign-in cancelled", "You can close this tab and sign in again from VetroLog whenever you like.")
		return nil, true
	}

	code := q.Get("code")
	if code == "" || state == "" {
		writeResultPage(w, http.StatusBadRequest, "Sign-in failed", "The sign-in response was incomplete. Please sign in again from VetroLog.")
		return nil, true
	}

	profile, err := s.HandleCallback(code, state)
	if err != nil {
		WriteFailurePage(w, err)
		return nil, true
	}
	return profile, false
}
