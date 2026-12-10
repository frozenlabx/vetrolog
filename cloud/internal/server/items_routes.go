package server

import (
	"net/http"
	"strconv"
	"time"

	"vetrolog/cloud/internal/httpx"
	"vetrolog/cloud/protocol"
)

func (s *Server) itemsRoutes() {
	if s.items == nil {
		return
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
	bad := func(w http.ResponseWriter, r *http.Request, detail string) {
		httpx.WriteProblem(w, r, http.StatusBadRequest, protocol.CodeInvalidRequest, detail)
	}

	s.mux.HandleFunc("GET /v1/vaults/{id}/changes", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		since := int64(0)
		if v := r.URL.Query().Get("since"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				bad(w, r, "since must be a number.")
				return
			}
			since = n
		}
		c, err := s.items.Changes(r.Context(), principal(r), r.PathValue("id"), since)
		ok(w, r, err, c)
	}))
	s.mux.HandleFunc("POST /v1/vaults/{id}/batch", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.BatchRequest
		if decode(w, r, &req) {
			res, err := s.items.Batch(r.Context(), principal(r), r.PathValue("id"), r.Header.Get(protocol.IdempotencyKeyHeader), req)
			ok(w, r, err, res)
		}
	}))
	s.mux.HandleFunc("GET /v1/vaults/{id}/items/{item}/versions", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		v, err := s.items.Versions(r.Context(), principal(r), r.PathValue("id"), r.PathValue("item"))
		ok(w, r, err, v)
	}))
	s.mux.HandleFunc("GET /v1/vaults/{id}/snapshot", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		at, err := time.Parse(time.RFC3339, r.URL.Query().Get("at"))
		if err != nil {
			bad(w, r, "at must be an RFC 3339 time.")
			return
		}
		snap, err := s.items.Snapshot(r.Context(), principal(r), r.PathValue("id"), at)
		ok(w, r, err, snap)
	}))
	s.mux.HandleFunc("POST /v1/vaults/{id}/rotation/begin", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RotationBeginRequest
		if decode(w, r, &req) {
			ok(w, r, s.keys.BeginRotation(r.Context(), principal(r), r.PathValue("id"), req), nil)
		}
	}))
	s.mux.HandleFunc("POST /v1/vaults/{id}/rotation/commit", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		ok(w, r, s.keys.CommitRotation(r.Context(), principal(r), r.PathValue("id")), nil)
	}))
}
