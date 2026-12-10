package server

import (
	"net/http"

	"vetrolog/cloud/internal/httpx"
	"vetrolog/cloud/protocol"
)

func (s *Server) accountRoutes() {
	if s.account == nil {
		return
	}
	s.mux.HandleFunc("POST /v1/me/delete", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.DeleteAccountRequest
		if !decode(w, r, &req) {
			return
		}
		if err := s.account.Delete(r.Context(), principal(r), req.Confirm); err != nil {
			s.writeError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	s.mux.HandleFunc("GET /v1/me/export", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		out, err := s.account.Export(r.Context(), principal(r))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="vetrolog-cloud-export.json"`)
		httpx.WriteJSON(w, http.StatusOK, out)
	}))
}
