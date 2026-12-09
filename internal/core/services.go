// Package core builds the long-lived services a VetroLog process needs, once.
//
// The desktop app serves its UI through two front doors (Wails bindings and
// the in-window HTTP API); both must use the same instances so they agree on
// open connections, the signed-in user and session analytics. The web daemon
// builds one set for itself.
package core

import (
	"crypto/sha256"
	"encoding/hex"
	"log"

	"vetrolog/internal/auth"
	"vetrolog/internal/db"
	"vetrolog/internal/telemetry"
)

// Services are shared by every part of one VetroLog process.
type Services struct {
	Conns     *db.ConnectionManager
	Auth      *auth.Service
	Telemetry *telemetry.Service
}

// New builds the services for one process. surface names it for analytics
// ("desktop" or "web"); authPort is where Google redirects after sign-in.
func New(surface string, authPort int) *Services {
	conns, err := db.NewConnectionManager()
	if err != nil {
		log.Printf("[Core] saved connections unavailable: %v", err)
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

	return &Services{Conns: conns, Auth: authSvc, Telemetry: tel}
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
