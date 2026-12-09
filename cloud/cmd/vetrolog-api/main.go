// Command vetrolog-api is the VetroLog Cloud API.
//
//	vetrolog-api serve     run the API (default)
//	vetrolog-api migrate   apply database migrations, then exit
//	vetrolog-api keygen    print new random secrets for TOKEN_SIGNING_KEY and REFRESH_TOKEN_PEPPER
//
// All settings come from the environment; see cloud/README.md.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"vetrolog/cloud/internal/config"
	"vetrolog/cloud/internal/server"
	"vetrolog/cloud/internal/store"
	"vetrolog/cloud/migrations"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(log)
	case "migrate":
		err = migrate(log)
	case "keygen":
		err = keygen()
	default:
		err = fmt.Errorf("unknown command %q (want serve or migrate)", cmd)
	}
	if err != nil {
		log.Error("fatal", "command", cmd, "error", err)
		os.Exit(1)
	}
}

// keygen prints fresh secrets, for `fly secrets set`. Nothing is stored.
func keygen() error {
	b := make([]byte, 64)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	fmt.Printf("TOKEN_SIGNING_KEY=%s\n", base64.StdEncoding.EncodeToString(b[:32]))
	fmt.Printf("REFRESH_TOKEN_PEPPER=%s\n", base64.StdEncoding.EncodeToString(b[32:]))
	return nil
}

func migrate(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	if cfg.MigrateDatabaseURL == "" {
		return errors.New("MIGRATE_DATABASE_URL (or DATABASE_URL) is not set")
	}
	ms, err := store.LoadMigrations(migrations.FS)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	n, err := store.Migrate(ctx, cfg.MigrateDatabaseURL, ms)
	if err != nil {
		return err
	}
	log.Info("migrations applied", "applied", n, "known", len(ms))
	return nil
}

func serve(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srvCfg := cfg
	var api *server.Server
	if cfg.DatabaseURL == "" {
		log.Warn("DATABASE_URL is not set; only /healthz and /v1/meta will work")
		api = server.New(srvCfg, log, nil)
	} else {
		pool, err := store.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer pool.Close()
		if err := cfg.CheckAuth(); err != nil {
			log.Warn("sign-in disabled", "reason", err.Error())
		}
		api = server.New(srvCfg, log, pool)
	}

	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr)
		errc <- httpSrv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}
