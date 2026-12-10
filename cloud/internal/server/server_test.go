package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"vetrolog/cloud/internal/config"
	"vetrolog/cloud/protocol"
)

func newTestServer(t *testing.T, mutate func(*config.Config)) http.Handler {
	t.Helper()
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil).Handler()
}

func do(h http.Handler, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestHealthAndMetaNeedNoDatabase(t *testing.T) {
	h := newTestServer(t, nil)
	if w := do(h, "GET", "/healthz", nil); w.Code != 200 {
		t.Fatalf("healthz = %d", w.Code)
	}
	w := do(h, "GET", "/v1/meta", nil) // no version header needed
	var m protocol.Meta
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &m) != nil || m.APIVersion != 1 || m.Limits.MaxItems == 0 {
		t.Fatalf("meta = %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/readyz", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without database = %d", w.Code)
	}
}

func TestSecurityHeadersAndRequestID(t *testing.T) {
	h := newTestServer(t, nil)
	w := do(h, "GET", "/v1/meta", map[string]string{"X-Request-ID": "abcdef12-client"})
	if w.Header().Get("X-Request-ID") != "abcdef12-client" {
		t.Fatal("well-formed request id not echoed")
	}
	for k, v := range map[string]string{"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"} {
		if w.Header().Get(k) != v {
			t.Errorf("%s = %q", k, w.Header().Get(k))
		}
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS header set")
	}
	w = do(h, "GET", "/v1/meta", map[string]string{"X-Request-ID": "bad id\nwith newline"})
	if id := w.Header().Get("X-Request-ID"); id == "" || strings.Contains(id, " ") {
		t.Fatalf("bad request id used: %q", id)
	}
}

func TestVersionGate(t *testing.T) {
	h := newTestServer(t, func(c *config.Config) { c.MinClientVersion = "1.7.0" })
	for _, tc := range []struct {
		version string
		want    int
	}{
		{"", http.StatusUpgradeRequired},
		{"1.6.9", http.StatusUpgradeRequired},
		{"garbage", http.StatusUpgradeRequired},
		{"1.7.0", http.StatusNotFound}, // passes the gate; no such route
		{"2.0.0", http.StatusNotFound},
	} {
		w := do(h, "GET", "/v1/anything", map[string]string{protocol.ClientVersionHeader: tc.version})
		if w.Code != tc.want {
			t.Errorf("version %q: %d, want %d", tc.version, w.Code, tc.want)
		}
		if w.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("version %q: content type %q", tc.version, w.Header().Get("Content-Type"))
		}
	}
}

func TestRateLimitPerClientIP(t *testing.T) {
	h := newTestServer(t, func(c *config.Config) {
		c.RateLimitPerMinute = 10 // burst 5
		c.ClientIPHeader = "Fly-Client-IP"
	})
	limited := 0
	for i := 0; i < 8; i++ {
		if do(h, "GET", "/v1/meta", map[string]string{"Fly-Client-IP": "203.0.113.7"}).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("never rate limited")
	}
	if w := do(h, "GET", "/v1/meta", map[string]string{"Fly-Client-IP": "203.0.113.8"}); w.Code != 200 {
		t.Fatalf("other client limited: %d", w.Code)
	}
	if w := do(h, "GET", "/healthz", map[string]string{"Fly-Client-IP": "203.0.113.7"}); w.Code != 200 {
		t.Fatalf("health check limited: %d", w.Code)
	}
}

func TestBodyLimit(t *testing.T) {
	h := newTestServer(t, nil)
	req := httptest.NewRequest("POST", "/v1/meta", strings.NewReader(strings.Repeat("x", maxBody+1)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d", w.Code)
	}
}
