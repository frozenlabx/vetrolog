package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/testutil"
	"vetrolog/cloud/protocol"
)

func TestSignInOverHTTP(t *testing.T) {
	pool := testutil.Database(t)
	g := testutil.NewFakeGoogle(t)
	const client = "app.apps.googleusercontent.com"
	cfg := testutil.Config(t, client)
	h := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), pool,
		WithIDTokenVerifier(auth.NewGoogleVerifier(cfg.GoogleClientIDs, g.Issuer, g.JWKSURL))).Handler()

	call := func(method, path string, body any, hdr map[string]string, out any) int {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set(protocol.ClientVersionHeader, "1.7.0")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if out != nil && w.Code < 300 {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatalf("%s %s: %v: %s", method, path, err, w.Body)
			}
		}
		return w.Code
	}

	var n protocol.NonceResponse
	if c := call("POST", "/v1/auth/nonce", nil, nil, &n); c != 200 {
		t.Fatalf("nonce = %d", c)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enc := make([]byte, protocol.EncPublicKeySize)
	var sess protocol.Session
	c := call("POST", "/v1/auth/google", protocol.GoogleSignInRequest{
		IDToken: g.IDToken(t, "zoe", client, n.Nonce, nil),
		NonceID: n.NonceID,
		Device:  protocol.DeviceRegistration{Name: "Zoe's Mac", Platform: "darwin", Surface: "desktop", EncPublicKey: enc, SignPublicKey: pub},
	}, nil, &sess)
	if c != 200 || sess.AccessToken == "" {
		t.Fatalf("google sign-in = %d", c)
	}

	bearer := map[string]string{"Authorization": "Bearer " + sess.AccessToken}
	var me protocol.Me
	if c := call("GET", "/v1/me", nil, bearer, &me); c != 200 || me.User.Email != "zoe@example.com" {
		t.Fatalf("me = %d %+v", c, me)
	}
	if c := call("GET", "/v1/me", nil, nil, nil); c != http.StatusUnauthorized {
		t.Fatalf("me without token = %d", c)
	}

	ts := time.Now().Unix()
	sig := ed25519.Sign(priv, protocol.RefreshSignaturePayload(sess.RefreshToken, ts))
	var sess2 protocol.Session
	if c := call("POST", "/v1/auth/refresh", protocol.RefreshRequest{RefreshToken: sess.RefreshToken}, map[string]string{
		protocol.DeviceSignatureHeader:     base64.StdEncoding.EncodeToString(sig),
		protocol.DeviceSignatureTimeHeader: strconv.FormatInt(ts, 10),
	}, &sess2); c != 200 || sess2.RefreshToken == "" {
		t.Fatalf("refresh = %d", c)
	}

	if c := call("POST", "/v1/auth/logout", nil, bearer, nil); c != http.StatusNoContent {
		t.Fatalf("logout = %d", c)
	}
	if c := call("POST", "/v1/auth/google", map[string]any{"unexpected": 1}, nil, nil); c != http.StatusBadRequest {
		t.Fatalf("unknown fields = %d", c)
	}
}

func TestSignInUnavailableWithoutConfig(t *testing.T) {
	h := newTestServer(t, nil) // no database, no keys
	w := do(h, "POST", "/v1/auth/nonce", map[string]string{protocol.ClientVersionHeader: "1.7.0"})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("nonce without config = %d", w.Code)
	}
}
