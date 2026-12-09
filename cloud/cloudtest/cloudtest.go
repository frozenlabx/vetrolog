// Package cloudtest runs the real VetroLog Cloud API in-process, on a fresh
// Postgres database, with a fake Google sign-in. The app's cloud client tests
// use it to exercise the whole flow end to end. Tests are skipped unless
// VETROLOG_TEST_DATABASE_URL names a Postgres superuser connection.
package cloudtest

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/server"
	"vetrolog/cloud/internal/testutil"
)

// ClientID is the Google client id the test server accepts.
const ClientID = "test-desktop.apps.googleusercontent.com"

// Server is a running API.
type Server struct {
	URL    string
	google *testutil.FakeGoogle
}

// Start runs the API until the test ends.
func Start(t *testing.T) *Server {
	t.Helper()
	pool := testutil.Database(t)
	g := testutil.NewFakeGoogle(t)
	cfg := testutil.Config(t, ClientID)
	cfg.AuthRateLimit = 10000 // tests sign in many times from one address
	cfg.RateLimitPerMinute = 10000
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(cfg, log, pool, server.WithIDTokenVerifier(auth.NewGoogleVerifier(cfg.GoogleClientIDs, g.Issuer, g.JWKSURL)))
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return &Server{URL: hs.URL, google: g}
}

// IDToken is what Google would return after user sub signs in with nonce.
func (s *Server) IDToken(t *testing.T, sub, nonce string) string {
	t.Helper()
	return s.google.IDToken(t, sub, ClientID, nonce, nil)
}
