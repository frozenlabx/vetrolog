package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vetrolog/internal/core"
	"vetrolog/internal/localstore"
)

func TestSavedQueryRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_TELEMETRY", "0")
	svcs := core.New("web", 8787)
	defer svcs.Local.Close()
	h := newAPIServer(svcs).handler()

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	w := do("POST", "/api/saved-queries/save", `{"name":"Top orders","folder":"reports","query":"SELECT * FROM orders"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d %s", w.Code, w.Body)
	}
	var saved localstore.SavedQuery
	_ = json.Unmarshal(w.Body.Bytes(), &saved)
	if saved.ID == "" || saved.Name != "Top orders" {
		t.Fatalf("saved %+v", saved)
	}

	w = do("GET", "/api/saved-queries", "")
	var list []localstore.SavedQuery
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w.Code != http.StatusOK || len(list) != 1 || list[0].ID != saved.ID {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}

	w = do("POST", "/api/saved-queries/save", `{"name":"","query":"SELECT 1"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Give the query a name") {
		t.Fatalf("invalid save = %d %s", w.Code, w.Body)
	}

	if w = do("POST", "/api/saved-queries/delete", `{"id":"`+saved.ID+`"}`); w.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if w = do("POST", "/api/saved-queries/delete", `{"id":"`+saved.ID+`"}`); w.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d", w.Code)
	}
	if w = do("GET", "/api/saved-queries", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("list after delete = %s", w.Body)
	}
}

func TestSavedQueryRoutesWithoutLocalDatabase(t *testing.T) {
	srv := &Server{}
	mux := http.NewServeMux()
	srv.registerSavedQueryRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/saved-queries", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "local database") {
		t.Fatalf("= %d %s", w.Code, w.Body)
	}
}
