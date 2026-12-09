// Package protocol holds the wire types shared by the VetroLog Cloud API and
// the VetroLog app. It must not import anything that can decrypt user data:
// the server only ever handles ciphertext.
package protocol

// APIVersion is the major version of the /v1 API.
const APIVersion = 1

// ClientVersionHeader carries the app version (semver, e.g. "1.7.0") on every
// /v1 request; older clients than Meta.MinClientVersion get 426.
const ClientVersionHeader = "X-VetroLog-Version"

// Meta is GET /v1/meta: what a client needs to know before signing in.
type Meta struct {
	APIVersion       int    `json:"api_version"`
	MinClientVersion string `json:"min_client_version"`
	SignupsOpen      bool   `json:"signups_open"`
	// DeviceSignIn: sign-in with a code is available (/v1/auth/device/*).
	DeviceSignIn bool   `json:"device_sign_in"`
	Limits       Limits `json:"limits"`
}

// Limits are the per-user quotas of this server (the free public instance is
// small; self-hosted servers can raise them).
type Limits struct {
	MaxItems       int `json:"max_items"`
	MaxItemBytes   int `json:"max_item_bytes"`
	MaxTotalBytes  int `json:"max_total_bytes"`
	VersionsKept   int `json:"versions_kept"`
	VersionDays    int `json:"version_days"`
	MaxTeamMembers int `json:"max_team_members"`
}

// Problem is an RFC 9457 error body (application/problem+json).
type Problem struct {
	Type      string `json:"type,omitempty"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Detail    string `json:"detail,omitempty"`
	Code      string `json:"code,omitempty"` // stable machine-readable reason
	RequestID string `json:"request_id,omitempty"`
}
