import { create } from 'zustand';
import { BrowserOpenURL } from '../../wailsjs/runtime/runtime';
import { cloudApi, emptyCloudStatus, type CloudDevice, type CloudStatus } from '@/services/cloudApi';
import { isWailsApp } from '@/services/apiBridge';
import { errorMessage } from '@/services/savedQueriesApi';

type Busy =
  | 'load'
  | 'signIn'
  | 'codeSignIn'
  | 'signOut'
  | 'setup'
  | 'confirm'
  | 'recover'
  | 'rotate'
  | 'devices'
  | 'sync'
  | 'export'
  | 'deleteAccount'
  | `device:${string}`
  | null;

interface CloudState {
  status: CloudStatus;
  devices: CloudDevice[];
  /** A recovery key to show once (after setup or rotation), until confirmed. */
  recoveryKey: string | null;
  busy: Busy;
  error: string | null;

  load: () => Promise<void>;
  refresh: () => Promise<void>;
  signIn: () => Promise<void>;
  cancelSignIn: () => Promise<void>;
  /** Sign in with a code entered on any browser (VS Code Remote, no browser here). */
  signInWithCode: () => Promise<void>;
  signOut: () => Promise<void>;
  setupEncryption: () => Promise<void>;
  confirmRecoveryKey: (typed: string) => Promise<boolean>;
  recoverWithKey: (typed: string) => Promise<boolean>;
  rotateRecoveryKey: () => Promise<void>;
  loadDevices: () => Promise<void>;
  syncNow: () => Promise<void>;
  exportAccount: () => Promise<boolean>;
  deleteAccount: (confirm: string) => Promise<boolean>;
  approveDevice: (id: string, fingerprint: string) => Promise<boolean>;
  denyDevice: (id: string) => Promise<void>;
  /** Resolves to true when the device had the keys; null on failure. */
  revokeDevice: (id: string) => Promise<boolean | null>;
  renameDevice: (id: string, name: string) => Promise<boolean>;
  clearError: () => void;
}

let signInPoll: ReturnType<typeof setInterval> | null = null;
const stopSignInPoll = () => {
  if (signInPoll) clearInterval(signInPoll);
  signInPoll = null;
};

const openExternal = (url: string) => {
  if (isWailsApp()) BrowserOpenURL(url);
  else window.open(url, '_blank', 'noopener,noreferrer');
};

export const useCloudStore = create<CloudState>((set, get) => {
  /** Runs an action, recording busy state and a user-readable error. */
  const run = async <T>(busy: Busy, fn: () => Promise<T>): Promise<T | undefined> => {
    set({ busy, error: null });
    try {
      return await fn();
    } catch (err) {
      set({ error: errorMessage(err) });
      // The session may have ended; pick up the server's view.
      cloudApi.status().then((status) => set({ status })).catch(() => {});
      return undefined;
    } finally {
      if (get().busy === busy) set({ busy: null });
    }
  };

  const afterChange = async () => {
    const status = await cloudApi.refresh();
    set({ status });
    if (status.signedIn && status.device?.status === 'active') {
      set({ devices: await cloudApi.listDevices() });
    }
  };

  /** Polls the local status until a sign-in (browser or code) finishes. */
  const waitForSignIn = () => {
    let attempts = 0;
    signInPoll = setInterval(async () => {
      attempts++;
      try {
        const status = await cloudApi.status();
        set({ status });
        if (status.signedIn) {
          stopSignInPoll();
          await run('load', afterChange);
        } else if (!status.signingIn || attempts > 800) {
          stopSignInPoll();
          if (status.error) set({ error: status.error });
        }
      } catch {
        // keep waiting
      }
    }, 1500);
  };

  return {
    status: emptyCloudStatus,
    devices: [],
    recoveryKey: null,
    busy: null,
    error: null,

    load: async () => {
      await run('load', async () => {
        let status = await cloudApi.status();
        set({ status });
        if (status.available && status.signedIn) {
          status = await cloudApi.refresh();
          set({ status });
          if (status.device?.status === 'active') set({ devices: await cloudApi.listDevices() });
        }
      });
    },

    refresh: async () => {
      try {
        const status = await cloudApi.refresh();
        set({ status });
      } catch (err) {
        set({ error: errorMessage(err) });
      }
    },

    signIn: async () => {
      stopSignInPoll();
      const url = await run('signIn', () => cloudApi.beginSignIn());
      if (!url) return;
      openExternal(url);
      set({ status: { ...get().status, signingIn: true } });
      waitForSignIn();
    },

    signInWithCode: async () => {
      stopSignInPoll();
      const code = await run('codeSignIn', () => cloudApi.beginCodeSignIn());
      if (!code) return;
      set({ status: { ...get().status, signingIn: true, codeSignIn: code } });
      waitForSignIn();
    },

    cancelSignIn: async () => {
      stopSignInPoll();
      await cloudApi.cancelSignIn().catch(() => {});
      set({ status: { ...get().status, signingIn: false, codeSignIn: undefined } });
    },

    signOut: async () => {
      await run('signOut', async () => {
        await cloudApi.signOut();
        set({ status: await cloudApi.status(), devices: [], recoveryKey: null });
      });
    },

    setupEncryption: async () => {
      await run('setup', async () => {
        const key = await cloudApi.setupEncryption();
        set({ recoveryKey: key, status: await cloudApi.status() });
      });
    },

    confirmRecoveryKey: async (typed) => {
      const ok = await run('confirm', async () => {
        await cloudApi.confirmRecoveryKey(typed);
        set({ recoveryKey: null });
        await afterChange();
        return true;
      });
      return ok === true;
    },

    recoverWithKey: async (typed) => {
      const ok = await run('recover', async () => {
        await cloudApi.recoverWithKey(typed);
        await afterChange();
        return true;
      });
      return ok === true;
    },

    rotateRecoveryKey: async () => {
      await run('rotate', async () => {
        const key = await cloudApi.rotateRecoveryKey();
        set({ recoveryKey: key, status: await cloudApi.status() });
      });
    },

    syncNow: async () => {
      set({ busy: 'sync', error: null });
      try {
        set({ status: await cloudApi.syncNow() });
      } catch {
        // Why it failed is in status.sync.lastError.
        await cloudApi.status().then((status) => set({ status })).catch(() => {});
      } finally {
        if (get().busy === 'sync') set({ busy: null });
      }
    },

    exportAccount: async () => (await run('export', () => cloudApi.exportAccount())) === true,

    deleteAccount: async (confirm) => {
      const ok = await run('deleteAccount', async () => {
        await cloudApi.deleteAccount(confirm);
        set({ status: await cloudApi.status(), devices: [], recoveryKey: null });
        return true;
      });
      return ok === true;
    },

    loadDevices: async () => {
      await run('devices', async () => set({ devices: await cloudApi.listDevices() }));
    },

    approveDevice: async (id, fingerprint) => {
      const ok = await run(`device:${id}`, async () => {
        await cloudApi.approveDevice(id, fingerprint);
        await afterChange();
        return true;
      });
      return ok === true;
    },

    denyDevice: async (id) => {
      await run(`device:${id}`, async () => {
        await cloudApi.denyDevice(id);
        await afterChange();
      });
    },

    revokeDevice: async (id) => {
      const rotate = await run(`device:${id}`, async () => {
        const r = await cloudApi.revokeDevice(id);
        await afterChange();
        return r;
      });
      return rotate ?? null;
    },

    renameDevice: async (id, name) => {
      const ok = await run(`device:${id}`, async () => {
        await cloudApi.renameDevice(id, name);
        await afterChange();
        return true;
      });
      return ok === true;
    },

    clearError: () => set({ error: null }),
  };
});
