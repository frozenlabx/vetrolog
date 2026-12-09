import * as AppBindings from '../../wailsjs/go/app/App';
import { apiFetch, isWailsApp } from './apiBridge';

export interface CloudDevice {
  id: string;
  name: string;
  platform: string;
  surface: string;
  status: 'pending' | 'active' | 'revoked';
  /** Computed on this device from the other device's public keys. */
  fingerprint: string;
  createdAt: string;
  lastSeenAt: string;
  current: boolean;
  /** The server now reports different keys for a device this one knew. */
  keyChanged: boolean;
}

export interface CloudSyncStatus {
  /** This device syncs (signed in, approved, recovery key confirmed). */
  ready: boolean;
  syncing: boolean;
  lastSyncAt?: string;
  lastError?: string;
  /** Changes received from other devices; lists reload when it moves. */
  changes: number;
  /** Conflict copies to review. */
  conflicts: number;
}

/** A sign-in with a code, waiting for the user to enter it. */
export interface CloudCodeSignIn {
  userCode: string;
  verificationUrl: string;
  expiresAt: string;
}

export interface CloudStatus {
  available: boolean;
  signedIn: boolean;
  signingIn: boolean;
  user?: { id: string; email: string; name: string; picture: string };
  device?: CloudDevice;
  setupDone: boolean;
  recoveryConfirmed: boolean;
  unlocked: boolean;
  rotationPending: boolean;
  offline: boolean;
  error?: string;
  sync: CloudSyncStatus;
  codeSignIn?: CloudCodeSignIn;
}

/** Kinds of synced records with history. */
export type CloudRecordKind = 'connection' | 'saved_query' | 'pref';

export interface CloudHistoryEntry {
  rev: number;
  at: string;
  /** Name of the device that saved this version. */
  device?: string;
  deleted: boolean;
  /** The record as saved (absent for deletions and unreadable versions). */
  data?: Record<string, unknown>;
  unreadable?: boolean;
}

export interface CloudConflict {
  kind: CloudRecordKind;
  /** The conflict copy. */
  id: string;
  originalId: string;
  name: string;
  at: string;
}

export interface CloudWorkspace {
  deviceId: string;
  deviceName: string;
  platform: string;
  surface: 'desktop' | 'web';
  tabs: { title: string; query: string; databaseId?: string }[];
  active: number;
  omitted?: number;
  savedAt: number;
}

export const emptyCloudStatus: CloudStatus = {
  available: false,
  signedIn: false,
  signingIn: false,
  setupDone: false,
  recoveryConfirmed: false,
  unlocked: false,
  rotationPending: false,
  offline: false,
  sync: { ready: false, syncing: false, changes: 0, conflicts: 0 },
};

async function jsonOrThrow<T>(res: Response): Promise<T> {
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error((body && typeof body.error === 'string' && body.error) || `Request failed (${res.status})`);
  }
  return body as T;
}

const post = async <T>(path: string, body?: unknown): Promise<T> =>
  jsonOrThrow<T>(
    await apiFetch(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  );

const asStatus = (s: unknown): CloudStatus => {
  const st = { ...emptyCloudStatus, ...(s as Partial<CloudStatus>) };
  return { ...st, sync: { ...emptyCloudStatus.sync, ...(st.sync ?? {}) } };
};

/** VetroLog Cloud, through the Wails bindings (desktop) or the local HTTP API (web / VS Code). */
export const cloudApi = {
  status: async (): Promise<CloudStatus> => {
    if (isWailsApp()) return asStatus(await AppBindings.CloudStatus());
    return asStatus(await jsonOrThrow(await apiFetch('/api/cloud/status')));
  },

  refresh: async (): Promise<CloudStatus> => {
    if (isWailsApp()) return asStatus(await AppBindings.CloudRefresh());
    return asStatus(await post('/api/cloud/refresh'));
  },

  /** Syncs now; the result (or why it failed) is in status.sync. */
  syncNow: async (): Promise<CloudStatus> => {
    if (isWailsApp()) return asStatus(await AppBindings.CloudSyncNow());
    return asStatus(await post('/api/cloud/sync'));
  },

  history: async (kind: CloudRecordKind, id: string): Promise<CloudHistoryEntry[]> => {
    if (isWailsApp()) return ((await AppBindings.CloudHistory(kind, id)) ?? []) as unknown as CloudHistoryEntry[];
    const q = new URLSearchParams({ kind, id });
    return (await jsonOrThrow<CloudHistoryEntry[]>(await apiFetch(`/api/cloud/history?${q}`))) ?? [];
  },

  restoreVersion: async (kind: CloudRecordKind, id: string, rev: number): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudRestoreVersion(kind, id, rev);
    await post('/api/cloud/history/restore', { kind, id, rev });
  },

  /** Restores everything as it was at `at`; returns how many records changed. */
  restoreSnapshot: async (at: Date): Promise<number> => {
    if (isWailsApp()) return AppBindings.CloudRestoreSnapshot(at.toISOString());
    return (await post<{ restored: number }>('/api/cloud/restore-snapshot', { at: at.toISOString() })).restored;
  },

  workspaces: async (): Promise<CloudWorkspace[]> => {
    if (isWailsApp()) return ((await AppBindings.CloudWorkspaces()) ?? []) as unknown as CloudWorkspace[];
    return (await jsonOrThrow<CloudWorkspace[]>(await apiFetch('/api/cloud/workspaces'))) ?? [];
  },

  conflicts: async (): Promise<CloudConflict[]> => {
    if (isWailsApp()) return ((await AppBindings.CloudConflicts()) ?? []) as unknown as CloudConflict[];
    return (await jsonOrThrow<CloudConflict[]>(await apiFetch('/api/cloud/conflicts'))) ?? [];
  },

  dismissConflict: async (id: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudDismissConflict(id);
    await post('/api/cloud/conflicts/dismiss', { id });
  },

  /**
   * Saves everything VetroLog Cloud stores about the account to a file the
   * user picks (desktop) or downloads it (browser). False if cancelled.
   */
  exportAccount: async (): Promise<boolean> => {
    const filename = 'vetrolog-cloud-export.json';
    if (isWailsApp()) {
      const json = await AppBindings.CloudExportAccount();
      return (await AppBindings.SaveExportFile(filename, '*.json', json)) !== '';
    }
    const res = await apiFetch('/api/cloud/export');
    if (!res.ok) await jsonOrThrow(res);
    const url = URL.createObjectURL(await res.blob());
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 10_000);
    return true;
  },

  /** Deletes the cloud account; confirm is the account's email address. */
  deleteAccount: async (confirm: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudDeleteAccount(confirm);
    await post('/api/cloud/delete-account', { confirm });
  },

  /** Starts a sign-in with a code (for remote machines); poll status. */
  beginCodeSignIn: async (): Promise<CloudCodeSignIn> => {
    if (isWailsApp()) return (await AppBindings.CloudBeginCodeSignIn()) as unknown as CloudCodeSignIn;
    return post<CloudCodeSignIn>('/api/cloud/sign-in/code');
  },

  /** Returns the Google sign-in URL to open. */
  beginSignIn: async (): Promise<string> => {
    if (isWailsApp()) return AppBindings.CloudBeginSignIn();
    return (await post<{ url: string }>('/api/cloud/sign-in')).url;
  },

  cancelSignIn: async (): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudCancelSignIn();
    await post('/api/cloud/sign-in/cancel');
  },

  signOut: async (): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudSignOut();
    await post('/api/cloud/sign-out');
  },

  /** Returns the recovery key (shown once). */
  setupEncryption: async (): Promise<string> => {
    if (isWailsApp()) return AppBindings.CloudSetupEncryption();
    return (await post<{ recoveryKey: string }>('/api/cloud/setup')).recoveryKey;
  },

  confirmRecoveryKey: async (key: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudConfirmRecoveryKey(key);
    await post('/api/cloud/recovery/confirm', { key });
  },

  recoverWithKey: async (key: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudRecoverWithKey(key);
    await post('/api/cloud/recovery/recover', { key });
  },

  /** Returns the new recovery key (shown once). */
  rotateRecoveryKey: async (): Promise<string> => {
    if (isWailsApp()) return AppBindings.CloudRotateRecoveryKey();
    return (await post<{ recoveryKey: string }>('/api/cloud/recovery/rotate')).recoveryKey;
  },

  listDevices: async (): Promise<CloudDevice[]> => {
    if (isWailsApp()) return ((await AppBindings.CloudListDevices()) ?? []) as unknown as CloudDevice[];
    return jsonOrThrow<CloudDevice[]>(await apiFetch('/api/cloud/devices'));
  },

  approveDevice: async (id: string, fingerprint: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudApproveDevice(id, fingerprint);
    await post('/api/cloud/devices/approve', { id, fingerprint });
  },

  denyDevice: async (id: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudDenyDevice(id);
    await post('/api/cloud/devices/deny', { id });
  },

  /** True when the device had the vault keys (change the passwords it could see). */
  revokeDevice: async (id: string): Promise<boolean> => {
    if (isWailsApp()) return AppBindings.CloudRevokeDevice(id);
    return (await post<{ rotationRequired: boolean }>('/api/cloud/devices/revoke', { id })).rotationRequired;
  },

  renameDevice: async (id: string, name: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.CloudRenameDevice(id, name);
    await post('/api/cloud/devices/rename', { id, name });
  },
};
