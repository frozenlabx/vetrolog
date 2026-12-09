package protocol

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
	"time"
)

// Sizes of device public keys (bytes).
const (
	// SignPublicKeySize is an Ed25519 public key.
	SignPublicKeySize = 32
	// EncPublicKeySize is an HPKE MLKEM768-X25519 public key (1184 + 32).
	EncPublicKeySize = 1216
)

// Device surfaces and statuses.
const (
	SurfaceDesktop = "desktop"
	SurfaceVSCode  = "vscode"

	DevicePending = "pending" // waiting for approval by another device
	DeviceActive  = "active"
	DeviceRevoked = "revoked"
)

// Refresh requests are signed by the device's Ed25519 key: a stolen refresh
// token is useless without the device.
const (
	DeviceSignatureHeader     = "X-Device-Signature"      // base64 (std) signature
	DeviceSignatureTimeHeader = "X-Device-Signature-Time" // unix seconds
)

// RefreshSignaturePayload is what the device signs to use a refresh token.
func RefreshSignaturePayload(refreshToken string, unixTime int64) []byte {
	return []byte("vetrolog-refresh-v1|" + strconv.FormatInt(unixTime, 10) + "|" + refreshToken)
}

// NonceResponse is POST /v1/auth/nonce. The app passes Nonce to Google as
// the sign-in nonce, then sends NonceID with the ID token.
type NonceResponse struct {
	NonceID   string    `json:"nonce_id"`
	Nonce     string    `json:"nonce"`
	ExpiresAt time.Time `json:"expires_at"`
}

// DeviceRegistration describes the device signing in. Private keys never
// leave the device.
type DeviceRegistration struct {
	Name          string `json:"name"`
	Platform      string `json:"platform"` // darwin, windows, linux
	Surface       string `json:"surface"`  // desktop, vscode
	EncPublicKey  []byte `json:"enc_pubkey"`
	SignPublicKey []byte `json:"sign_pubkey"`
}

// GoogleSignInRequest is POST /v1/auth/google.
type GoogleSignInRequest struct {
	IDToken string             `json:"id_token"`
	NonceID string             `json:"nonce_id"`
	Device  DeviceRegistration `json:"device"`
}

// RefreshRequest is POST /v1/auth/refresh (signed, see RefreshSignaturePayload).
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// User is the signed-in account.
type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Picture   string    `json:"picture"`
	CreatedAt time.Time `json:"created_at"`
}

// Device is a signed-in app install.
type Device struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Platform    string    `json:"platform"`
	Surface     string    `json:"surface"`
	Fingerprint string    `json:"fingerprint"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

// Session is returned by sign-in and refresh.
type Session struct {
	AccessToken           string    `json:"access_token"`
	AccessTokenExpiresAt  time.Time `json:"access_token_expires_at"`
	RefreshToken          string    `json:"refresh_token"`
	RefreshTokenExpiresAt time.Time `json:"refresh_token_expires_at"`
	User                  User      `json:"user"`
	Device                Device    `json:"device"`
}

// Me is GET /v1/me.
type Me struct {
	User   User   `json:"user"`
	Device Device `json:"device"`
}

// Stable problem codes clients act on.
const (
	CodeUnauthorized      = "unauthorized"        // sign in again
	CodeTokenExpired      = "token_expired"       // refresh, then retry
	CodeRefreshInProgress = "refresh_in_progress" // another process just refreshed: reload the stored token
	CodeSignupsClosed     = "signups_closed"
	CodeDeviceRevoked     = "device_revoked"
	CodeInvalidRequest    = "invalid_request"
)

// DeviceFingerprint is what users compare (on both screens) before approving
// a new device: 60 bits of a hash of its public keys, as three groups of six
// digits. Clients compute it themselves; they never trust the server's copy.
func DeviceFingerprint(encPublicKey, signPublicKey []byte) string {
	h := sha256.New()
	h.Write([]byte("vetrolog-device-fingerprint-v1"))
	h.Write(encPublicKey)
	h.Write(signPublicKey)
	sum := h.Sum(nil)
	n := binary.BigEndian.Uint64(sum[:8]) >> 4 // 60 bits
	d := fmt.Sprintf("%018d", n%1_000_000_000_000_000_000)
	return d[0:6] + " " + d[6:12] + " " + d[12:18]
}

// DeviceSignInStartRequest is POST /v1/auth/device/start: sign in with a
// code shown here and entered on another device's browser (VS Code Remote,
// machines without a browser).
type DeviceSignInStartRequest struct {
	Device DeviceRegistration `json:"device"`
}

// DeviceSignInStart tells the user where to go and what to type. Handle is
// secret: only the app that started the sign-in can finish it.
type DeviceSignInStart struct {
	Handle          string    `json:"handle"`
	UserCode        string    `json:"user_code"`
	VerificationURL string    `json:"verification_url"`
	ExpiresAt       time.Time `json:"expires_at"`
	Interval        int       `json:"interval"` // seconds between polls
}

// DeviceSignInPollRequest is POST /v1/auth/device/poll.
type DeviceSignInPollRequest struct {
	Handle string `json:"handle"`
}

// DeviceSignInPoll: Session is set once the user finished signing in;
// until then Pending is true.
type DeviceSignInPoll struct {
	Pending bool     `json:"pending"`
	Session *Session `json:"session,omitempty"`
}

// Codes of sign-in with a code.
const (
	CodeDeviceSignInOff     = "device_sign_in_off"     // not configured on this server
	CodeDeviceSignInExpired = "device_sign_in_expired" // start again
	CodeDeviceSignInDenied  = "device_sign_in_denied"  // the user said no
)
