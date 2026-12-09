package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vetrolog/internal/core"
)

func TestPrefsRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VETROLOG_TELEMETRY", "0")
	svcs := core.New("web", 8787)
	defer svcs.Local.Close()
	if svcs.Prefs == nil {
		t.Fatal("preferences not available")
	}
	h := newAPIServer(svcs).handler()

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	if w := do("GET", "/api/prefs/settings.appearance", ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"value":null}` {
		t.Fatalf("empty get = %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/prefs/settings.appearance", `{"theme":"dark"}`); w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/prefs/settings.appearance", ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"value":{"theme":"dark"}}` {
		t.Fatalf("get = %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/prefs/settings.appearance", `{oops`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d", w.Code)
	}
	if w := do("POST", "/api/prefs/secret.stuff", `{}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown key = %d", w.Code)
	}
}
