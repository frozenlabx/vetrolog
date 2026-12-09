package cloud

import (
	"context"
	"errors"
	"log"
	"time"

	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/api"
)

// CodeSignIn is a sign-in with a code: the user opens VerificationURL in any
// browser (another computer or a phone) and enters UserCode. For VS Code
// Remote and machines where the Google sign-in page can't reach VetroLog.
type CodeSignIn struct {
	UserCode        string    `json:"userCode"`
	VerificationURL string    `json:"verificationUrl"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

type codeSignIn struct {
	info     CodeSignIn
	handle   string
	interval time.Duration
	cancel   context.CancelFunc
}

// ErrCodeSignInOff: the server doesn't offer sign-in with a code.
var ErrCodeSignInOff = errors.New("signing in with a code isn't available on this server; sign in with Google in your browser instead")

// BeginCodeSignIn starts a sign-in with a code and returns what to show the
// user. It completes in the background; Status shows the progress.
func (s *Service) BeginCodeSignIn(ctx context.Context) (*CodeSignIn, error) {
	if !s.Available() {
		return nil, ErrNotConfigured
	}
	s.mu.Lock()
	dk, err := s.deviceKeysLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, s.fail(err)
	}
	start, err := s.api.DeviceSignInStart(ctx, s.registration(dk))
	if api.IsCode(err, protocol.CodeDeviceSignInOff) {
		return nil, s.fail(ErrCodeSignInOff)
	}
	if err != nil {
		return nil, s.fail(err)
	}
	pollCtx, cancel := context.WithDeadline(context.Background(), start.ExpiresAt.Add(time.Minute))
	cs := &codeSignIn{
		info:   CodeSignIn{UserCode: start.UserCode, VerificationURL: start.VerificationURL, ExpiresAt: start.ExpiresAt},
		handle: start.Handle, interval: time.Duration(max(start.Interval, 1)) * time.Second, cancel: cancel,
	}
	s.mu.Lock()
	if s.code != nil {
		s.code.cancel()
	}
	s.code = cs
	s.lastError = ""
	s.mu.Unlock()
	go s.pollCodeSignIn(pollCtx, cs)
	info := cs.info
	return &info, nil
}

func (s *Service) pollCodeSignIn(ctx context.Context, cs *codeSignIn) {
	defer cs.cancel()
	t := time.NewTicker(cs.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.endCodeSignIn(cs, errors.New("the sign-in code expired; get a new one"))
			return
		case <-t.C:
		}
		res, err := s.api.DeviceSignInPoll(ctx, cs.handle)
		if errors.Is(err, api.ErrOffline) || errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		if err != nil {
			s.endCodeSignIn(cs, err)
			return
		}
		if res.Pending || res.Session == nil {
			continue
		}
		s.op.Lock()
		s.mu.Lock()
		current := s.code == cs
		if current {
			s.code = nil
		}
		s.mu.Unlock()
		if current {
			if err := s.signedIn(context.Background(), res.Session); err != nil {
				log.Printf("[Cloud] sign-in with a code: %v", err)
			}
		}
		s.op.Unlock()
		return
	}
}

// endCodeSignIn ends a sign-in with a code that failed (unless replaced or
// cancelled meanwhile).
func (s *Service) endCodeSignIn(cs *codeSignIn, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.code == cs {
		s.code = nil
		s.lastError = err.Error()
	}
}
