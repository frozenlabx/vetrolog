// Package core builds the long-lived services a VetroLog process needs, once.
//
// The desktop app serves its UI through two front doors (Wails bindings and
// the in-window HTTP API); both must use the same instances so they agree on
// open connections, the signed-in user and session analytics. The web daemon
// builds one set for itself.
package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"time"

	"vetrolog/cloud/protocol"
	"vetrolog/internal/auth"
	"vetrolog/internal/cloud"
	"vetrolog/internal/db"
	"vetrolog/internal/localstore"
	"vetrolog/internal/secretstore"
	"vetrolog/internal/telemetry"
	"vetrolog/internal/version"
)

// Services are shared by every part of one VetroLog process.
type Services struct {
	Conns     *db.ConnectionManager
	Auth      *auth.Service
	Telemetry *telemetry.Service
	// Local is the local database (~/.vetrolog/vetrolog.db); nil if it could
	// not be opened, in which case connections use the old JSON file.
	Local *localstore.DB
	// SavedQueries and Prefs are nil when Local is.
	SavedQueries *localstore.SavedQueryRepo
	Prefs        *localstore.PrefsRepo
	// Cloud is VetroLog Cloud (never nil; Available() is false when this
	// build has no cloud API configured).
	Cloud *cloud.Service

	stopSync context.CancelFunc
}

// StartSync runs cloud sync in the background until Close. It does nothing
// when this build has no cloud, or the local database is unavailable; until
// the user signs in and sets up encryption it only waits.
func (s *Services) StartSync() {
	if s == nil || s.Cloud == nil || s.stopSync != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stopSync = cancel
	go s.Cloud.RunSync(ctx)
}

// Close stops background work started by StartSync.
func (s *Services) Close() {
	if s != nil && s.stopSync != nil {
		s.stopSync()
		s.stopSync = nil
	}
}

// New builds the services for one process. surface names it for analytics
// ("desktop" or "web"); authPort is where Google redirects after sign-in.
func New(surface string, authPort int) *Services {
	local, store, dataKey := openConnectionStore()
	var conns *db.ConnectionManager // nil when no store works: callers report it
	if store != nil {
		conns = db.NewConnectionManagerWithStore(store)
	}
	tel := telemetry.NewService(surface)
	authSvc := auth.NewService(authPort)

	// Record a sign-in once, whichever route completed it.
	authSvc.SetOnLoginSuccess(func(profile *auth.UserProfile) {
		tel.SetUserID(HashSubjectID(profile.ID))
		tel.Track(telemetry.BuildUserSignedInEvent("google"))
	})
	if u := authSvc.GetCurrentUser(); u != nil {
		tel.SetUserID(HashSubjectID(u.ID))
	}

	svcs := &Services{Conns: conns, Auth: authSvc, Telemetry: tel, Local: local}
	if local != nil {
		svcs.SavedQueries = localstore.NewSavedQueryRepo(local)
		if prefs, err := localstore.NewPrefsRepo(local, dataKey); err != nil {
			log.Printf("[Core] preferences unavailable: %v", err)
		} else {
			svcs.Prefs = prefs
		}
	}
	svcs.Cloud = newCloud(surface, authSvc, local)
	enableSync(svcs, store, dataKey)
	return svcs
}

// enableSync connects cloud sync to the local database: saved connections,
// saved queries and the preferences that follow the user (appearance).
func enableSync(svcs *Services, store db.ConnectionStore, dataKey []byte) {
	if svcs.Local == nil || !svcs.Cloud.Available() || svcs.Prefs == nil {
		return
	}
	conns, ok := store.(*localstore.ConnectionRepo)
	if !ok {
		return
	}
	state, err := localstore.NewSyncState(svcs.Local, dataKey)
	if err != nil {
		log.Printf("[Core] cloud sync unavailable: %v", err)
		return
	}
	sources := map[string]cloud.Source{
		localstore.KindConnection: conns,
		localstore.KindSavedQuery: svcs.SavedQueries,
		localstore.KindPref:       svcs.Prefs,
	}
	if ws, err := localstore.NewWorkspaceRepo(svcs.Local, dataKey, svcs.Prefs, svcs.Cloud.DeviceID); err != nil {
		log.Printf("[Core] workspace sync unavailable: %v", err)
	} else {
		sources[localstore.KindWorkspace] = ws
	}
	svcs.Cloud.EnableSync(cloud.SyncOptions{DB: svcs.Local, State: state, Sources: sources})
}

// newCloud builds the VetroLog Cloud service. Google sign-ins it starts hand
// their ID token back to it.
func newCloud(surface string, authSvc *auth.Service, local *localstore.DB) *cloud.Service {
	off, _ := cloud.New(cloud.Options{})
	url := cloud.APIURL()
	if url == "" {
		return off
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("[Core] cloud disabled: %v", err)
		return off
	}
	secrets, err := secretstore.NewFileStore(filepath.Join(home, ".vetrolog", "keys"))
	if err != nil {
		log.Printf("[Core] cloud disabled: %v", err)
		return off
	}
	opts := cloud.Options{
		APIURL: url, AppVersion: version.CurrentVersion, Surface: protocol.SurfaceDesktop, Secrets: secrets,
		SignInURL: func(nonce string) (string, error) {
			u, _, err := authSvc.GenerateCloudAuthURL(nonce)
			return u, err
		},
	}
	if surface == "web" {
		opts.Surface = protocol.SurfaceVSCode
	}
	if local != nil {
		opts.KV = local
	}
	svc, err := cloud.New(opts)
	if err != nil {
		log.Printf("[Core] cloud disabled: %v", err)
		return off
	}
	authSvc.SetOnIDToken(func(idToken, nonce string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := svc.CompleteSignIn(ctx, idToken, nonce); err != nil {
			log.Printf("[Core] cloud sign-in failed: %v", err)
		}
	})
	return svc
}

// openConnectionStore opens the local database and moves saved connections
// into it from the old JSON file (once). If the database cannot be used, the
// app keeps working on the JSON file as before.
// It also returns the local data key, which encrypts secrets in the database.
func openConnectionStore() (*localstore.DB, db.ConnectionStore, []byte) {
	legacy, legacyErr := db.NewStore()
	fallback := func(why error) (*localstore.DB, db.ConnectionStore, []byte) {
		log.Printf("[Core] local database unavailable, using connections.json: %v", why)
		if legacyErr != nil {
			log.Printf("[Core] saved connections unavailable: %v", legacyErr)
			return nil, nil, nil
		}
		return nil, legacy, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fallback(err)
	}
	dir := filepath.Join(home, ".vetrolog")
	keys, err := secretstore.NewFileStore(filepath.Join(dir, "keys"))
	if err != nil {
		return fallback(err)
	}
	key, err := keys.GetOrCreate("local-data", 32)
	if err != nil {
		return fallback(err)
	}
	local, err := localstore.Open(filepath.Join(dir, "vetrolog.db"))
	if err != nil {
		return fallback(err)
	}
	repo, err := localstore.NewConnectionRepo(local, key)
	if err != nil {
		local.Close()
		return fallback(err)
	}
	if legacyErr == nil {
		if n, err := repo.ImportLegacy(legacy); err != nil {
			// Keep the JSON file working rather than show an empty list; the
			// import is retried on the next start.
			local.Close()
			return fallback(err)
		} else if n > 0 {
			log.Printf("[Core] moved %d saved connection(s) into the local database", n)
		}
	}
	return local, repo, key
}

// HashSubjectID turns a Google account id into the pseudonymous analytics id
// (sha256, hex). It returns "" for "".
func HashSubjectID(sub string) string {
	if sub == "" {
		return ""
	}
	h := sha256.Sum256([]byte(sub))
	return hex.EncodeToString(h[:])
}
