// Package testutil provides a fresh, migrated Postgres database and a fake
// Google sign-in for tests. Database tests are skipped unless
// VETROLOG_TEST_DATABASE_URL names a Postgres superuser connection.
package testutil

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/config"
	"vetrolog/cloud/internal/store"
	"vetrolog/cloud/migrations"
)

// Database returns a pool on a new, migrated database, dropped after the test.
func Database(t *testing.T) *pgxpool.Pool {
	t.Helper()
	admin := os.Getenv("VETROLOG_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("VETROLOG_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("vl_t_%d", time.Now().UnixNano())
	c, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	c.Close(ctx)
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), admin)
		if err == nil {
			_, _ = c.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
			c.Close(context.Background())
		}
	})
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	ms, err := store.LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, u.String(), ms); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Config is a valid configuration with sign-in enabled for clientID.
func Config(t *testing.T, clientID string) config.Config {
	t.Helper()
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	cfg.TokenSigningKey = key
	cfg.TokenVerifyKeys = []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}
	cfg.RefreshPepper = make([]byte, 32)
	_, _ = rand.Read(cfg.RefreshPepper)
	cfg.GoogleClientIDs = []string{clientID}
	return cfg
}

// FakeGoogle is an OpenID provider that signs ID tokens like Google does.
// It also runs Google's device flow (sign-in with a code).
type FakeGoogle struct {
	Issuer        string
	JWKSURL       string
	DeviceCodeURL string
	TokenURL      string
	signer        jose.Signer

	mu     sync.Mutex
	codes  map[string]*fakeDeviceCode // by device_code
	nextID int
	Secret string // the device client's secret the token endpoint wants
	Polls  int    // token endpoint calls
}

type fakeDeviceCode struct {
	userCode, clientID, sub string
	denied                  bool
}

// NewFakeGoogle starts the fake provider (its JWKS endpoint).
func NewFakeGoogle(t *testing.T) *FakeGoogle {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwk := jose.JSONWebKey{Key: &key.PublicKey, KeyID: "test-key", Algorithm: "RS256", Use: "sig"}
	f := &FakeGoogle{codes: map[string]*fakeDeviceCode{}, Secret: "device-secret"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device/code":
			f.deviceCode(w, r)
		case "/token":
			f.token(w, r)
		default:
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
		}
	}))
	t.Cleanup(srv.Close)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test-key"))
	if err != nil {
		t.Fatal(err)
	}
	f.Issuer, f.JWKSURL, f.signer = srv.URL, srv.URL+"/certs", signer
	f.DeviceCodeURL, f.TokenURL = srv.URL+"/device/code", srv.URL+"/token"
	return f
}

func (f *FakeGoogle) deviceCode(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	dc := fmt.Sprintf("dc-%d", f.nextID)
	uc := fmt.Sprintf("ABCD-%04d", f.nextID)
	f.codes[dc] = &fakeDeviceCode{userCode: uc, clientID: r.PostForm.Get("client_id")}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"device_code": dc, "user_code": uc, "verification_url": "https://www.google.com/device",
		"expires_in": 1800, "interval": 0,
	})
}

func (f *FakeGoogle) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Polls++
	oauthErr := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	c := f.codes[r.PostForm.Get("device_code")]
	switch {
	case r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || r.PostForm.Get("client_secret") != f.Secret || c == nil:
		oauthErr("invalid_client")
	case c.denied:
		oauthErr("access_denied")
	case c.sub == "":
		oauthErr("authorization_pending")
	default:
		raw, err := f.sign(f.claims(c.sub, c.clientID, ""))
		if err != nil {
			oauthErr("server_error")
			return
		}
		delete(f.codes, r.PostForm.Get("device_code"))
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": raw, "access_token": "at", "token_type": "Bearer"})
	}
}

// EnterCode is the user typing userCode at google.com/device and signing in
// as sub (or saying no).
func (f *FakeGoogle) EnterCode(userCode, sub string, allow bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.codes {
		if c.userCode == userCode {
			c.sub, c.denied = sub, !allow
			return true
		}
	}
	return false
}

func (f *FakeGoogle) claims(sub, audience, nonce string) map[string]any {
	now := time.Now()
	return map[string]any{
		"iss":            f.Issuer,
		"aud":            audience,
		"sub":            sub,
		"email":          sub + "@example.com",
		"email_verified": true,
		"name":           "User " + sub,
		"picture":        "https://example.com/" + sub + ".png",
		"nonce":          nonce,
		"iat":            now.Unix(),
		"exp":            now.Add(time.Hour).Unix(),
	}
}

func (f *FakeGoogle) sign(claims map[string]any) (string, error) {
	return jwt.Signed(f.signer).Claims(claims).Serialize()
}

// IDToken is a Google-style ID token. Override claims via extra.
func (f *FakeGoogle) IDToken(t *testing.T, sub, audience, nonce string, extra map[string]any) string {
	t.Helper()
	claims := f.claims(sub, audience, nonce)
	for k, v := range extra {
		claims[k] = v
	}
	raw, err := f.sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
