// Package api is a typed client for the VetroLog Cloud API (cloud/).
package api

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"vetrolog/cloud/protocol"
)

// Error is a failure reported by the API.
type Error struct {
	Status int
	Code   string // protocol.Code*
	Detail string // safe to show to the user
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return fmt.Sprintf("VetroLog Cloud returned %d", e.Status)
}

// IsCode reports whether err is an API error with code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// ErrOffline means the API could not be reached.
var ErrOffline = errors.New("VetroLog Cloud can't be reached right now. Your data is safe on this device; sync resumes when you're back online.")

// Client calls the API. It holds no tokens; callers pass them in.
type Client struct {
	base    *url.URL
	version string // app version, sent on every request
	http    *http.Client
}

// New returns a client for baseURL (e.g. https://api.vetrolog.dev).
func New(baseURL, appVersion string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("invalid cloud API URL %q", baseURL)
	}
	if u.Scheme == "http" && u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" {
		return nil, errors.New("the cloud API must use https (http is allowed only for localhost)")
	}
	return &Client{base: u, version: appVersion, http: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (c *Client) do(ctx context.Context, method, path, bearer string, hdr map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path).String(), body)
	if err != nil {
		return err
	}
	req.Header.Set(protocol.ClientVersionHeader, c.version)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrOffline
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return ErrOffline
	}
	if resp.StatusCode >= 300 {
		var p protocol.Problem
		_ = json.Unmarshal(data, &p)
		if p.Status == 0 {
			p.Status = resp.StatusCode
		}
		if resp.StatusCode >= 500 && p.Code == "" {
			return ErrOffline
		}
		return &Error{Status: p.Status, Code: p.Code, Detail: p.Detail}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Meta is GET /v1/meta.
func (c *Client) Meta(ctx context.Context) (*protocol.Meta, error) {
	var m protocol.Meta
	return &m, c.do(ctx, "GET", "/v1/meta", "", nil, nil, &m)
}

// Nonce starts a sign-in.
func (c *Client) Nonce(ctx context.Context) (*protocol.NonceResponse, error) {
	var n protocol.NonceResponse
	return &n, c.do(ctx, "POST", "/v1/auth/nonce", "", nil, nil, &n)
}

// SignInWithGoogle exchanges a Google ID token for a session.
func (c *Client) SignInWithGoogle(ctx context.Context, req protocol.GoogleSignInRequest) (*protocol.Session, error) {
	var s protocol.Session
	return &s, c.do(ctx, "POST", "/v1/auth/google", "", nil, req, &s)
}

// Refresh spends a refresh token, signed with the device key.
func (c *Client) Refresh(ctx context.Context, refreshToken string, device ed25519.PrivateKey) (*protocol.Session, error) {
	ts := time.Now().Unix()
	sig := ed25519.Sign(device, protocol.RefreshSignaturePayload(refreshToken, ts))
	var s protocol.Session
	return &s, c.do(ctx, "POST", "/v1/auth/refresh", "", map[string]string{
		protocol.DeviceSignatureHeader:     base64.StdEncoding.EncodeToString(sig),
		protocol.DeviceSignatureTimeHeader: strconv.FormatInt(ts, 10),
	}, protocol.RefreshRequest{RefreshToken: refreshToken}, &s)
}

// Logout ends the session.
func (c *Client) Logout(ctx context.Context, access string) error {
	return c.do(ctx, "POST", "/v1/auth/logout", access, nil, nil, nil)
}

// Keys returns the device's view of the account's keys and devices.
func (c *Client) Keys(ctx context.Context, access string) (*protocol.Keys, error) {
	var k protocol.Keys
	return &k, c.do(ctx, "GET", "/v1/crypto/keys", access, nil, nil, &k)
}

// Setup sets up encryption (first device).
func (c *Client) Setup(ctx context.Context, access string, req protocol.CryptoSetupRequest) error {
	return c.do(ctx, "POST", "/v1/crypto/setup", access, nil, req, nil)
}

// ConfirmRecovery records that the user re-typed the recovery key.
func (c *Client) ConfirmRecovery(ctx context.Context, access string) error {
	return c.do(ctx, "POST", "/v1/crypto/recovery/confirm", access, nil, nil, nil)
}

// RecoveryChallenge starts recovery.
func (c *Client) RecoveryChallenge(ctx context.Context, access string) (*protocol.RecoveryChallenge, error) {
	var ch protocol.RecoveryChallenge
	return &ch, c.do(ctx, "POST", "/v1/crypto/recovery/challenge", access, nil, nil, &ch)
}

// RecoveryComplete finishes recovery.
func (c *Client) RecoveryComplete(ctx context.Context, access string, req protocol.RecoveryCompleteRequest) error {
	return c.do(ctx, "POST", "/v1/crypto/recovery/complete", access, nil, req, nil)
}

// RotateRecovery replaces the recovery key.
func (c *Client) RotateRecovery(ctx context.Context, access string, req protocol.RecoveryRotateRequest) error {
	return c.do(ctx, "PUT", "/v1/crypto/recovery", access, nil, req, nil)
}

// ApproveDevice lets a pending device in.
func (c *Client) ApproveDevice(ctx context.Context, access, id string, req protocol.ApproveDeviceRequest) error {
	return c.do(ctx, "POST", "/v1/devices/"+url.PathEscape(id)+"/approve", access, nil, req, nil)
}

// DenyDevice refuses a pending device.
func (c *Client) DenyDevice(ctx context.Context, access, id string) error {
	return c.do(ctx, "POST", "/v1/devices/"+url.PathEscape(id)+"/deny", access, nil, nil, nil)
}

// RevokeDevice signs a device out for good.
func (c *Client) RevokeDevice(ctx context.Context, access, id string) (*protocol.RevokeDeviceResponse, error) {
	var r protocol.RevokeDeviceResponse
	return &r, c.do(ctx, "POST", "/v1/devices/"+url.PathEscape(id)+"/revoke", access, nil, nil, &r)
}

// RenameDevice renames a device.
func (c *Client) RenameDevice(ctx context.Context, access, id, name string) error {
	return c.do(ctx, "PATCH", "/v1/devices/"+url.PathEscape(id), access, nil, protocol.RenameDeviceRequest{Name: name}, nil)
}
