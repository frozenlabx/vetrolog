package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"vetrolog/internal/localstore"
)

const savedQueriesUnavailable = "Saved queries are unavailable because VetroLog could not open its local database."

func (s *Server) registerSavedQueryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/saved-queries", func(w http.ResponseWriter, r *http.Request) {
		if s.queries == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": savedQueriesUnavailable})
			return
		}
		list, err := s.queries.List()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, list)
	})

	mux.HandleFunc("POST /api/saved-queries/save", func(w http.ResponseWriter, r *http.Request) {
		if s.queries == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": savedQueriesUnavailable})
			return
		}
		var q localstore.SavedQuery
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&q); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		saved, err := s.queries.Save(q)
		var invalid localstore.InvalidSavedQueryError
		switch {
		case errors.As(err, &invalid):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": invalid.Error()})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, saved)
		}
	})

	mux.HandleFunc("POST /api/saved-queries/delete", func(w http.ResponseWriter, r *http.Request) {
		if s.queries == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": savedQueriesUnavailable})
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || req.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
			return
		}
		err := s.queries.Delete(req.ID)
		switch {
		case errors.Is(err, localstore.ErrSavedQueryNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	})
}
