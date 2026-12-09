package app

import (
	"context"
	"time"

	"vetrolog/internal/cloud"
)

// cloudCtx bounds one cloud call (the API may be waking from sleep).
func cloudCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

// CloudStatus returns the last known VetroLog Cloud state (no network).
func (a *App) CloudStatus() cloud.Status { return a.cloud.Status() }

// CloudRefresh fetches the account's keys and devices.
func (a *App) CloudRefresh() (cloud.Status, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.Refresh(ctx)
}

// CloudSyncNow syncs right away and returns the new state.
func (a *App) CloudSyncNow() (cloud.Status, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	err := a.cloud.SyncNow(ctx)
	return a.cloud.Status(), err
}

// CloudHistory lists the saved versions of a synced record, newest first.
// kind: "connection", "saved_query" or "pref".
func (a *App) CloudHistory(kind, id string) ([]cloud.HistoryEntry, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.History(ctx, kind, id)
}

// CloudRestoreVersion makes an earlier version of a record the current one.
func (a *App) CloudRestoreVersion(kind, id string, rev int64) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RestoreVersion(ctx, kind, id, rev)
}

// CloudRestoreSnapshot restores everything as it was at an RFC 3339 time
// and returns how many records changed.
func (a *App) CloudRestoreSnapshot(at string) (int, error) {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return 0, err
	}
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RestoreSnapshot(ctx, t)
}

// CloudWorkspaces returns the open tabs of the user's other devices.
func (a *App) CloudWorkspaces() ([]cloud.DeviceWorkspace, error) { return a.cloud.Workspaces() }

// CloudConflicts lists conflict copies to review.
func (a *App) CloudConflicts() ([]cloud.Conflict, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.Conflicts(ctx)
}

// CloudDismissConflict removes a conflict copy from the list (the copy stays).
func (a *App) CloudDismissConflict(id string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.DismissConflict(ctx, id)
}

// CloudExportAccount returns (as JSON) everything VetroLog Cloud stores
// about the account; the UI saves it with SaveExportFile.
func (a *App) CloudExportAccount() (string, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	b, err := a.cloud.ExportAccount(ctx)
	return string(b), err
}

// CloudDeleteAccount deletes the cloud account; confirm is its email.
func (a *App) CloudDeleteAccount(confirm string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.DeleteAccount(ctx, confirm)
}

// CloudBeginSignIn returns the Google URL to open; poll CloudStatus.
func (a *App) CloudBeginSignIn() (string, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.BeginSignIn(ctx)
}

// CloudBeginCodeSignIn starts a sign-in with a code (enter it at the
// returned URL on any browser); poll CloudStatus.
func (a *App) CloudBeginCodeSignIn() (*cloud.CodeSignIn, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.BeginCodeSignIn(ctx)
}

// CloudCancelSignIn stops waiting for a sign-in.
func (a *App) CloudCancelSignIn() {
	if a.cloud.Available() {
		a.cloud.CancelSignIn()
	}
}

// CloudSetupEncryption sets up encryption and returns the recovery key.
func (a *App) CloudSetupEncryption() (string, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.SetupEncryption(ctx)
}

// CloudConfirmRecoveryKey checks the user saved the recovery key.
func (a *App) CloudConfirmRecoveryKey(key string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.ConfirmRecoveryKey(ctx, key)
}

// CloudRecoverWithKey lets this device in with the recovery key.
func (a *App) CloudRecoverWithKey(key string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RecoverWithKey(ctx, key)
}

// CloudRotateRecoveryKey replaces the recovery key and returns the new one.
func (a *App) CloudRotateRecoveryKey() (string, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RotateRecoveryKey(ctx)
}

// CloudListDevices lists the account's devices.
func (a *App) CloudListDevices() ([]cloud.DeviceInfo, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.ListDevices(ctx)
}

// CloudApproveDevice lets a waiting device in, after the user compared its
// security code (fingerprint) on both screens.
func (a *App) CloudApproveDevice(id, fingerprint string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.ApproveDevice(ctx, id, fingerprint)
}

// CloudDenyDevice refuses a waiting device.
func (a *App) CloudDenyDevice(id string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.DenyDevice(ctx, id)
}

// CloudRevokeDevice signs another device out for good; true means it had
// the keys (change the database passwords it could see).
func (a *App) CloudRevokeDevice(id string) (bool, error) {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RevokeDevice(ctx, id)
}

// CloudRenameDevice renames a device.
func (a *App) CloudRenameDevice(id, name string) error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.RenameDevice(ctx, id, name)
}

// CloudSignOut removes this device from VetroLog Cloud.
func (a *App) CloudSignOut() error {
	ctx, cancel := cloudCtx()
	defer cancel()
	return a.cloud.SignOut(ctx)
}
