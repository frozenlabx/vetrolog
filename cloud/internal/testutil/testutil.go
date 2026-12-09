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
type FakeGoogle struct {
	Issuer  string
	JWKSURL string
	signer  jose.Signer
}

// NewFakeGoogle starts the fake provider (its JWKS endpoint).
func NewFakeGoogle(t *testing.T) *FakeGoogle {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwk := jose.JSONWebKey{Key: &key.PublicKey, KeyID: "test-key", Algorithm: "RS256", Use: "sig"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	}))
	t.Cleanup(srv.Close)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test-key"))
	if err != nil {
		t.Fatal(err)
	}
	return &FakeGoogle{Issuer: srv.URL, JWKSURL: srv.URL + "/certs", signer: signer}
}

// IDToken is a Google-style ID token. Override claims via extra.
func (f *FakeGoogle) IDToken(t *testing.T, sub, audience, nonce string, extra map[string]any) string {
	t.Helper()
	now := time.Now()
	claims := map[string]any{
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
	for k, v := range extra {
		claims[k] = v
	}
	raw, err := jwt.Signed(f.signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
