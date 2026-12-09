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
	"strings"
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

// IsStatus reports whether err is an API error with HTTP status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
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
	p, query, _ := strings.Cut(path, "?")
	u := c.base.JoinPath(p)
	u.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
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

// DeviceSignInStart starts a sign-in with a code.
func (c *Client) DeviceSignInStart(ctx context.Context, reg protocol.DeviceRegistration) (*protocol.DeviceSignInStart, error) {
	var out protocol.DeviceSignInStart
	return &out, c.do(ctx, "POST", "/v1/auth/device/start", "", nil, protocol.DeviceSignInStartRequest{Device: reg}, &out)
}

// DeviceSignInPoll checks whether the user entered the code yet.
func (c *Client) DeviceSignInPoll(ctx context.Context, handle string) (*protocol.DeviceSignInPoll, error) {
	var out protocol.DeviceSignInPoll
	return &out, c.do(ctx, "POST", "/v1/auth/device/poll", "", nil, protocol.DeviceSignInPollRequest{Handle: handle}, &out)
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

// DeleteAccount deletes the account; confirm is its email address.
func (c *Client) DeleteAccount(ctx context.Context, access, confirm string) error {
	return c.do(ctx, "POST", "/v1/me/delete", access, nil, protocol.DeleteAccountRequest{Confirm: confirm}, nil)
}

// ExportAccount returns everything the server stores about the account.
func (c *Client) ExportAccount(ctx context.Context, access string) (*protocol.AccountExport, error) {
	var out protocol.AccountExport
	if err := c.do(ctx, "GET", "/v1/me/export", access, nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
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

func vaultPath(vaultID string) string { return "/v1/vaults/" + url.PathEscape(vaultID) }

// Changes returns the vault's items changed after seq since.
func (c *Client) Changes(ctx context.Context, access, vaultID string, since int64) (*protocol.Changes, error) {
	var ch protocol.Changes
	return &ch, c.do(ctx, "GET", vaultPath(vaultID)+"/changes?since="+strconv.FormatInt(since, 10), access, nil, nil, &ch)
}

// Batch writes items. idemKey makes a retry of the same batch safe.
func (c *Client) Batch(ctx context.Context, access, vaultID, idemKey string, req protocol.BatchRequest) (*protocol.BatchResult, error) {
	var r protocol.BatchResult
	return &r, c.do(ctx, "POST", vaultPath(vaultID)+"/batch", access, map[string]string{protocol.IdempotencyKeyHeader: idemKey}, req, &r)
}

// Versions returns an item's history, newest first.
func (c *Client) Versions(ctx context.Context, access, vaultID, itemID string) ([]protocol.ItemVersion, error) {
	var v []protocol.ItemVersion
	return v, c.do(ctx, "GET", vaultPath(vaultID)+"/items/"+url.PathEscape(itemID)+"/versions", access, nil, nil, &v)
}

// Snapshot returns the vault as it was at a time.
func (c *Client) Snapshot(ctx context.Context, access, vaultID string, at time.Time) (*protocol.Snapshot, error) {
	var s protocol.Snapshot
	return &s, c.do(ctx, "GET", vaultPath(vaultID)+"/snapshot?at="+url.QueryEscape(at.UTC().Format(time.RFC3339)), access, nil, nil, &s)
}

// BeginRotation starts replacing a vault's key.
func (c *Client) BeginRotation(ctx context.Context, access, vaultID string, req protocol.RotationBeginRequest) error {
	return c.do(ctx, "POST", vaultPath(vaultID)+"/rotation/begin", access, nil, req, nil)
}

// CommitRotation ends a key rotation.
func (c *Client) CommitRotation(ctx context.Context, access, vaultID string) error {
	return c.do(ctx, "POST", vaultPath(vaultID)+"/rotation/commit", access, nil, nil, nil)
}
