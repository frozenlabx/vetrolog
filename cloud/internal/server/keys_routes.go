package server

import (
	"net/http"

	"vetrolog/cloud/internal/httpx"
	"vetrolog/cloud/protocol"
)

func (s *Server) keysRoutes() {
	if s.keys == nil {
		return // authRoutes already answers 503 for sign-in; these need it
	}
	ok := func(w http.ResponseWriter, r *http.Request, err error, v any) {
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, v)
	}

	s.mux.HandleFunc("POST /v1/crypto/setup", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.CryptoSetupRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.Setup(r.Context(), principal(r), req), nil)
		}
	}))
	s.mux.HandleFunc("GET /v1/crypto/keys", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		k, err := s.keys.Keys(r.Context(), principal(r))
		ok(w, r, err, k)
	}))
	s.mux.HandleFunc("POST /v1/crypto/recovery/confirm", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ok(w, r, s.keys.ConfirmRecovery(r.Context(), principal(r)), nil)
	}))
	s.mux.HandleFunc("POST /v1/crypto/recovery/challenge", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		c, err := s.keys.RecoveryChallenge(r.Context(), principal(r))
		ok(w, r, err, c)
	}))
	s.mux.HandleFunc("POST /v1/crypto/recovery/complete", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RecoveryCompleteRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.RecoveryComplete(r.Context(), principal(r), req), nil)
		}
	}))
	s.mux.HandleFunc("PUT /v1/crypto/recovery", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RecoveryRotateRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.RotateRecovery(r.Context(), principal(r), req), nil)
		}
	}))

	s.mux.HandleFunc("PATCH /v1/devices/{id}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RenameDeviceRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.Rename(r.Context(), principal(r), r.PathValue("id"), req.Name), nil)
		}
	}))
	s.mux.HandleFunc("POST /v1/devices/{id}/approve", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.ApproveDeviceRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.Approve(r.Context(), principal(r), r.PathValue("id"), req), nil)
		}
	}))
	s.mux.HandleFunc("POST /v1/devices/{id}/deny", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ok(w, r, s.keys.Deny(r.Context(), principal(r), r.PathValue("id")), nil)
	}))
	s.mux.HandleFunc("POST /v1/devices/{id}/revoke", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		res, err := s.keys.Revoke(r.Context(), principal(r), r.PathValue("id"))
		ok(w, r, err, res)
	}))
}
