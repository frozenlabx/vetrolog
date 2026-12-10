package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/httpx"
	"vetrolog/cloud/protocol"
)

type principalKey struct{}

// principal is the authenticated caller (set by requireAuth).
func principal(r *http.Request) *auth.Principal {
	p, _ := r.Context().Value(principalKey{}).(*auth.Principal)
	return p
}

// writeError shows an auth.Error as is; anything else is logged and shown
// as a generic failure (no internals in responses).
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *auth.Error
	if errors.As(err, &ae) {
		httpx.WriteProblem(w, r, ae.Status, ae.Code, ae.Detail)
		return
	}
	s.log.Error("request failed", "path", r.URL.Path, "error", err, "request_id", httpx.RequestID(r.Context()))
	httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "unavailable",
		"VetroLog Cloud is having trouble right now. Your data is safe on this device; please try again shortly.")
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, protocol.CodeInvalidRequest, "The request body is not valid.")
		return false
	}
	return true
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.Authenticate(r.Context(), r.Header.Get("Authorization"))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
	}
}

func (s *Server) authRoutes() {
	if s.auth == nil {
		unavailable := func(w http.ResponseWriter, r *http.Request) {
			httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "signin_unavailable", "Sign-in is not set up on this server.")
		}
		for _, p := range []string{"POST /v1/auth/nonce", "POST /v1/auth/google", "POST /v1/auth/refresh", "POST /v1/auth/logout", "GET /v1/me", "POST /v1/auth/device/start", "POST /v1/auth/device/poll"} {
			s.mux.HandleFunc(p, unavailable)
		}
		return
	}
	// Sign-in endpoints get a tighter per-IP limit than the rest of the API.
	strict := httpx.RateLimit(s.cfg.AuthRateLimit, s.cfg.ClientIPHeader)
	handle := func(pattern string, h http.HandlerFunc) { s.mux.Handle(pattern, strict(h)) }

	handle("POST /v1/auth/nonce", func(w http.ResponseWriter, r *http.Request) {
		n, err := s.auth.Nonce(r.Context())
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, n)
	})

	handle("POST /v1/auth/google", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.GoogleSignInRequest
		if !decode(w, r, &req) {
			return
		}
		sess, err := s.auth.SignInWithGoogle(r.Context(), req)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sess)
	})

	handle("POST /v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RefreshRequest
		if !decode(w, r, &req) {
			return
		}
		sess, err := s.auth.Refresh(r.Context(), req.RefreshToken,
			r.Header.Get(protocol.DeviceSignatureHeader), r.Header.Get(protocol.DeviceSignatureTimeHeader))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sess)
	})

	handle("POST /v1/auth/device/start", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.DeviceSignInStartRequest
		if !decode(w, r, &req) {
			return
		}
		start, err := s.auth.StartDeviceSignIn(r.Context(), req)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, start)
	})
	handle("POST /v1/auth/device/poll", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.DeviceSignInPollRequest
		if !decode(w, r, &req) {
			return
		}
		res, err := s.auth.PollDeviceSignIn(r.Context(), req.Handle)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, res)
	})

	s.mux.HandleFunc("POST /v1/auth/logout", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if err := s.auth.SignOut(r.Context(), principal(r)); err != nil {
			s.writeError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	s.mux.HandleFunc("GET /v1/me", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		me, err := s.auth.Me(r.Context(), principal(r))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, me)
	}))
}
