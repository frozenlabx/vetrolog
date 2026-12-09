// Package config reads the API's settings from the environment. Secrets
// (database URLs, signing keys) come only from the environment (Fly
// secrets), never from files in the repository.
package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"vetrolog/cloud/protocol"
)

// Config is the API configuration.
type Config struct {
	Addr               string        // listen address, e.g. ":8080"
	DatabaseURL        string        // pooled endpoint, role vetrolog_app
	MigrateDatabaseURL string        // direct endpoint, role vetrolog_migrator
	MinClientVersion   string        // older apps get 426 Upgrade Required
	SignupsOpen        bool          // false: existing users only
	ClientIPHeader     string        // trusted proxy header with the client IP ("Fly-Client-IP")
	RateLimitPerMinute int           // per client IP
	AuthRateLimit      int           // per client IP per minute, sign-in endpoints
	ChangeCache        bool          // answer idle sync polls from memory (only with one API instance)
	ShutdownTimeout    time.Duration //
	Limits             protocol.Limits

	// Sign-in. Secrets: TOKEN_SIGNING_KEY, TOKEN_SIGNING_KEY_PREV,
	// REFRESH_TOKEN_PEPPER (make them with `vetrolog-api keygen`).
	GoogleClientIDs []string // accepted ID token audiences (the app's OAuth clients)
	// Sign-in with a code (VS Code Remote, headless machines): a Google
	// "TVs and Limited Input devices" client, used by the server only.
	// Off unless both are set (GOOGLE_DEVICE_CLIENT_ID/_SECRET).
	GoogleDeviceClientID     string
	GoogleDeviceClientSecret string
	GoogleDeviceCodeURL      string
	GoogleTokenURL           string
	DevicePollInterval       time.Duration      // least time between polls of Google
	TokenSigningKey          ed25519.PrivateKey // signs access tokens
	TokenVerifyKeys          []ed25519.PublicKey
	RefreshPepper            []byte // keys the refresh-token hashes
	AccessTokenTTL           time.Duration
	// DeviceCacheTTL is how long a device's status is trusted from memory.
	// Revoking a device clears it at once on the instance that did it; with
	// several instances (ChangeCache off) it is short.
	DeviceCacheTTL   time.Duration
	RefreshTTL       time.Duration // sliding
	RefreshFamilyTTL time.Duration // absolute
}

// DeviceSignIn reports whether sign-in with a code is configured.
func (c Config) DeviceSignIn() bool {
	return c.GoogleDeviceClientID != "" && c.GoogleDeviceClientSecret != ""
}

// CheckAuth reports what is missing for sign-in to work.
func (c Config) CheckAuth() error {
	var missing []string
	if len(c.GoogleClientIDs) == 0 {
		missing = append(missing, "GOOGLE_CLIENT_IDS")
	}
	if c.TokenSigningKey == nil {
		missing = append(missing, "TOKEN_SIGNING_KEY")
	}
	if len(c.RefreshPepper) == 0 {
		missing = append(missing, "REFRESH_TOKEN_PEPPER")
	}
	if len(missing) > 0 {
		return fmt.Errorf("sign-in is not configured: set %s", strings.Join(missing, ", "))
	}
	return nil
}

// Load reads the configuration with getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		Addr:               or(getenv("ADDR"), ":8080"),
		DatabaseURL:        getenv("DATABASE_URL"),
		MigrateDatabaseURL: or(getenv("MIGRATE_DATABASE_URL"), getenv("DATABASE_URL")),
		MinClientVersion:   or(getenv("MIN_CLIENT_VERSION"), "1.6.0"),
		SignupsOpen:        getenv("SIGNUPS_OPEN") != "false",
		ClientIPHeader:     getenv("CLIENT_IP_HEADER"),
		ShutdownTimeout:    15 * time.Second,
		// Sized for the free public instance (see cloud/README.md, "Staying inside the free tiers").
		Limits: protocol.Limits{
			MaxItems:       1000,
			MaxItemBytes:   64 << 10,
			MaxTotalBytes:  10 << 20,
			VersionsKept:   10,
			VersionDays:    14,
			MaxTeamMembers: 5,
		},
	}
	// Long-lived access tokens and cached device status let the database
	// sleep between an idle app's polls (Neon free tier); revocation still
	// applies at once because the cache entry is dropped.
	c.AccessTokenTTL = time.Hour
	c.RefreshTTL = 30 * 24 * time.Hour
	c.RefreshFamilyTTL = 180 * 24 * time.Hour
	for _, id := range strings.Split(getenv("GOOGLE_CLIENT_IDS"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			c.GoogleClientIDs = append(c.GoogleClientIDs, id)
		}
	}
	c.GoogleDeviceClientID = strings.TrimSpace(getenv("GOOGLE_DEVICE_CLIENT_ID"))
	c.GoogleDeviceClientSecret = strings.TrimSpace(getenv("GOOGLE_DEVICE_CLIENT_SECRET"))
	c.GoogleDeviceCodeURL = "https://oauth2.googleapis.com/device/code"
	c.GoogleTokenURL = "https://oauth2.googleapis.com/token"
	c.DevicePollInterval = 5 * time.Second
	if c.DeviceSignIn() {
		// Its ID tokens come straight from Google to this server.
		c.GoogleClientIDs = append(c.GoogleClientIDs, c.GoogleDeviceClientID)
	}
	if v := getenv("TOKEN_SIGNING_KEY"); v != "" {
		seed, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(seed) != ed25519.SeedSize {
			return c, errors.New("TOKEN_SIGNING_KEY must be 32 bytes, base64 (use `vetrolog-api keygen`)")
		}
		c.TokenSigningKey = ed25519.NewKeyFromSeed(seed)
		c.TokenVerifyKeys = append(c.TokenVerifyKeys, c.TokenSigningKey.Public().(ed25519.PublicKey))
	}
	if v := getenv("TOKEN_SIGNING_KEY_PREV"); v != "" { // still accepted while rotating
		seed, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(seed) != ed25519.SeedSize {
			return c, errors.New("TOKEN_SIGNING_KEY_PREV must be 32 bytes, base64")
		}
		c.TokenVerifyKeys = append(c.TokenVerifyKeys, ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
	}
	if v := getenv("REFRESH_TOKEN_PEPPER"); v != "" {
		p, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(p) < 32 {
			return c, errors.New("REFRESH_TOKEN_PEPPER must be at least 32 bytes, base64 (use `vetrolog-api keygen`)")
		}
		c.RefreshPepper = p
	}

	var err error
	if c.RateLimitPerMinute, err = intOr(getenv("RATE_LIMIT_PER_MINUTE"), 120); err != nil {
		return c, fmt.Errorf("RATE_LIMIT_PER_MINUTE: %w", err)
	}
	c.ChangeCache = getenv("CHANGE_CACHE") != "off"
	c.DeviceCacheTTL = time.Hour
	if !c.ChangeCache {
		c.DeviceCacheTTL = time.Minute
	}
	if c.AuthRateLimit, err = intOr(getenv("AUTH_RATE_LIMIT_PER_MINUTE"), 30); err != nil {
		return c, fmt.Errorf("AUTH_RATE_LIMIT_PER_MINUTE: %w", err)
	}
	if !validVersion(c.MinClientVersion) {
		return c, errors.New("MIN_CLIENT_VERSION must look like 1.6.0")
	}
	return c, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func intOr(v string, def int) (int, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err == nil && n <= 0 {
		err = errors.New("must be positive")
	}
	return n, err
}

func validVersion(v string) bool {
	_, ok := ParseVersion(v)
	return ok
}

// ParseVersion parses "1.6.2" (an optional leading "v" and any "-pre"/"+build"
// suffix are ignored) into comparable parts.
func ParseVersion(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// VersionLess reports whether a < b (both valid versions).
func VersionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}
