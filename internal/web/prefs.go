package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"vetrolog/internal/localstore"
)

const prefsUnavailable = "preferences are unavailable because VetroLog could not open its local database"

func (s *Server) registerPrefsRoutes(mux *http.ServeMux) {
	// GET returns {"value": <stored JSON or null>}.
	mux.HandleFunc("GET /api/prefs/{key}", func(w http.ResponseWriter, r *http.Request) {
		if s.prefs == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": prefsUnavailable})
			return
		}
		v, err := s.prefs.Get(r.PathValue("key"))
		switch {
		case errors.Is(err, localstore.ErrUnknownPref):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			if v == nil {
				v = json.RawMessage("null")
			}
			writeJSON(w, http.StatusOK, map[string]json.RawMessage{"value": v})
		}
	})

	// POST stores the request body (a JSON document).
	mux.HandleFunc("POST /api/prefs/{key}", func(w http.ResponseWriter, r *http.Request) {
		if s.prefs == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": prefsUnavailable})
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, localstore.MaxPrefSize+1))
		if err != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "preference is too large"})
			return
		}
		err = s.prefs.Set(r.PathValue("key"), body)
		var invalid localstore.InvalidPrefError
		switch {
		case errors.Is(err, localstore.ErrUnknownPref):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		case errors.As(err, &invalid):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": invalid.Error()})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	})
}
