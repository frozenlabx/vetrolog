// Package server wires the API's routes and middleware.
package server

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/account"
	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/config"
	"vetrolog/cloud/internal/httpx"
	"vetrolog/cloud/internal/items"
	"vetrolog/cloud/internal/keys"
	"vetrolog/cloud/protocol"
)

// maxBody bounds request bodies; sync batches (later) set their own limit.
const maxBody = 1 << 20

// Server is the API.
type Server struct {
	cfg     config.Config
	log     *slog.Logger
	pool    *pgxpool.Pool    // nil in tests that need no database
	auth    *auth.Service    // nil when sign-in is not configured
	keys    *keys.Service    // nil when auth is
	items   *items.Service   // nil when auth is
	account *account.Service // nil when auth is
	mux     *http.ServeMux
}

// Option customizes New.
type Option func(*options)

type options struct{ google auth.IDTokenVerifier }

// WithIDTokenVerifier replaces Google's ID token verification (tests).
func WithIDTokenVerifier(v auth.IDTokenVerifier) Option {
	return func(o *options) { o.google = v }
}

// New builds the API. Sign-in is enabled when there is a database and
// cfg.CheckAuth passes.
func New(cfg config.Config, log *slog.Logger, pool *pgxpool.Pool, opts ...Option) *Server {
	var o options
	for _, f := range opts {
		f(&o)
	}
	s := &Server{cfg: cfg, log: log, pool: pool, mux: http.NewServeMux()}
	if pool != nil && cfg.CheckAuth() == nil {
		if o.google == nil {
			o.google = auth.NewGoogleVerifier(cfg.GoogleClientIDs, auth.GoogleIssuer, auth.GoogleJWKSURL)
		}
		s.auth = auth.NewService(pool, cfg, o.google, log)
		s.keys = keys.NewService(pool, log, s.auth.ForgetDevice)
		s.items = items.NewService(pool, log, items.Options{Limits: cfg.Limits, ChangeCache: cfg.ChangeCache})
		s.keys.OnVaultChanged(s.items.Forget)
		s.account = account.NewService(pool, s.auth.ForgetDevice, s.items.Forget)
	}
	s.routes()
	s.authRoutes()
	s.keysRoutes()
	s.itemsRoutes()
	s.accountRoutes()
	return s
}

// Handler is the API with all middleware applied.
func (s *Server) Handler() http.Handler {
	return httpx.Chain(s.mux,
		httpx.Recover(s.log),
		httpx.WithRequestID,
		httpx.Logging(s.log),
		httpx.SecurityHeaders,
		httpx.MaxBody(maxBody),
		httpx.VersionGate(s.cfg.MinClientVersion),
		httpx.RateLimit(s.cfg.RateLimitPerMinute, s.cfg.ClientIPHeader),
	)
}

func (s *Server) routes() {
	// Liveness and readiness never touch the database: Fly checks them
	// every 30 s, which would keep Neon awake (and use up its free hours).
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.pool == nil {
			httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "not_ready", "The database is not configured.")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})

	s.mux.HandleFunc("GET /v1/meta", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, protocol.Meta{
			APIVersion:       protocol.APIVersion,
			MinClientVersion: s.cfg.MinClientVersion,
			SignupsOpen:      s.cfg.SignupsOpen,
			DeviceSignIn:     s.auth != nil && s.cfg.DeviceSignIn(),
			Limits:           s.cfg.Limits,
		})
	})

	// Anything else is a JSON 404, not Go's text one.
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteProblem(w, r, http.StatusNotFound, "not_found", "No such endpoint.")
	})
}
