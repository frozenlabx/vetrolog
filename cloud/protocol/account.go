package protocol

import "time"

// DeleteAccountRequest is POST /v1/me/delete. Confirm must be the account's
// email address, so an account is never deleted by accident. Only an
// approved device may delete the account.
type DeleteAccountRequest struct {
	Confirm string `json:"confirm"`
}

// AccountExport is GET /v1/me/export: everything the server stores about
// the account. Item contents are end-to-end encrypted: only the user's
// devices can read them.
type AccountExport struct {
	ExportedAt time.Time      `json:"exported_at"`
	User       User           `json:"user"`
	Devices    []Device       `json:"devices"`
	Vaults     []ExportVault  `json:"vaults"`
	Events     []AccountEvent `json:"events"`
	Note       string         `json:"note"`
}

// ExportVault is one vault with its current items.
type ExportVault struct {
	ID                string `json:"id"`
	Kind              string `json:"kind"`
	CurrentKeyVersion int    `json:"current_key_version"`
	Items             []Item `json:"items"`
}

// AccountEvent is an entry of the account's audit log.
type AccountEvent struct {
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
	DeviceID string    `json:"device_id,omitempty"`
	Target   string    `json:"target,omitempty"`
}

// CodeConfirmMismatch: the confirmation text didn't match.
const CodeConfirmMismatch = "confirm_mismatch"
