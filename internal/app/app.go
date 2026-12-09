package app

import (
	"context"
	"sync"

	"vetrolog/internal/auth"
	"vetrolog/internal/broadcaster"
	"vetrolog/internal/cloud"
	"vetrolog/internal/config"
	"vetrolog/internal/core"
	"vetrolog/internal/db"
	"vetrolog/internal/discovery"
	"vetrolog/internal/localstore"
	"vetrolog/internal/server"
	"vetrolog/internal/telemetry"
	"vetrolog/internal/updater"
)

// App manages the backend subsystems, Wails runtime context, and exported methods
type App struct {
	mu          sync.RWMutex
	ctx         context.Context
	config      *config.Config
	broadcaster *broadcaster.Broadcaster
	batcher     *broadcaster.MutationBatcher
	server      *server.Server
	mdns        *discovery.MDNSService
	updater     *updater.Service
	telemetry   *telemetry.Service
	dbManager   *db.ConnectionManager
	authService *auth.Service
	queries     *localstore.SavedQueryRepo
	cloud       *cloud.Service
	prefs       *localstore.PrefsRepo
}

// NewApp creates a new App struct with initialized subsystems. svcs are the
// process-wide services, shared with the in-window HTTP API.
func NewApp(svcs *core.Services) *App {
	cfg := config.DefaultConfig()
	b := broadcaster.NewBroadcaster()
	batcher := broadcaster.NewMutationBatcher(b, cfg.BatchFlushWindow, cfg.MaxBatchSize)
	srv := server.NewServer(cfg, b, batcher)
	upd := updater.NewService()
	tel := svcs.Telemetry
	dbMgr := svcs.Conns
	authSvc := svcs.Auth

	return &App{
		queries:     svcs.SavedQueries,
		cloud:       svcs.Cloud,
		prefs:       svcs.Prefs,
		config:      cfg,
		broadcaster: b,
		batcher:     batcher,
		server:      srv,
		updater:     upd,
		telemetry:   tel,
		dbManager:   dbMgr,
		authService: authSvc,
	}
}
