import { prefsApi, type PrefKey } from '@/services/prefsApi';

/** What is stored in the local database: the value and when it was saved. */
interface StoredPref<T> {
  at: number;
  value: T;
}

interface PrefSyncOptions<T> {
  /** Backend key; a function when it depends on the app (desktop or VS Code). */
  key: PrefKey | (() => PrefKey);
  /** localStorage key of the browser copy (also where older versions kept it). */
  localKey: string;
  /** Reads/writes the browser copy in its existing format. */
  readLocal: () => T | null;
  writeLocal: (value: T) => void;
  /** Turns a stored value back into T, or null if it is unusable. */
  parse: (raw: unknown) => T | null;
  /**
   * false: the browser copy is removed once the database has the value
   * (for secrets such as AI API keys). It is still written while the
   * database is unavailable, so nothing is lost.
   */
  keepLocalCopy: boolean;
}

export interface PrefSync<T> {
  /** Records the value the store started with, so an identical save is a no-op. */
  prime: (value: T) => void;
  /** Saves a changed value: browser copy now, database shortly after. */
  save: (value: T) => void;
  /** The user (or VS Code) changed it: a stored value must not overwrite it. */
  markTouched: () => void;
  /**
   * Loads the value from the database at startup and applies it, unless the
   * browser copy is newer or the user already changed it. Moves a value
   * kept only in the browser into the database (once).
   */
  hydrate: (apply: (value: T) => void) => Promise<void>;
  /**
   * Re-reads the database after another device changed the value (cloud
   * sync) and applies it, unless a local change is still being saved.
   */
  reload: (apply: (value: T) => void) => Promise<void>;
  flush: () => Promise<void>;
}

const pending = new Set<PrefSync<unknown>>();

function flushAll() {
  for (const p of pending) void p.flush();
}

if (typeof window !== 'undefined') {
  window.addEventListener('pagehide', flushAll);
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'hidden') flushAll();
  });
}

export function createPrefSync<T>(opts: PrefSyncOptions<T>): PrefSync<T> {
  const atKey = `${opts.localKey}__savedAt`;
  const key = () => (typeof opts.key === 'function' ? opts.key() : opts.key);
  let last = '';
  let touched = false;
  let queued: StoredPref<T> | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const localAt = (): number => {
    try {
      return Number(localStorage.getItem(atKey)) || 0;
    } catch {
      return 0;
    }
  };

  const keepLocal = (stored: StoredPref<T>) => {
    try {
      opts.writeLocal(stored.value);
      localStorage.setItem(atKey, String(stored.at));
    } catch {
      // Storage full or unavailable: the database copy still exists.
    }
  };

  const dropLocal = () => {
    try {
      localStorage.removeItem(opts.localKey);
      localStorage.removeItem(atKey);
    } catch {
      // Ignore
    }
  };

  const self: PrefSync<T> = {
    prime(value) {
      last = JSON.stringify(value);
    },

    markTouched() {
      touched = true;
    },

    save(value) {
      const json = JSON.stringify(value);
      if (json === last) return;
      last = json;
      touched = true;
      const stored = { at: Date.now(), value };
      if (opts.keepLocalCopy) keepLocal(stored);
      queued = stored;
      pending.add(self as PrefSync<unknown>);
      clearTimeout(timer);
      timer = setTimeout(() => void self.flush(), 400);
    },

    async flush() {
      clearTimeout(timer);
      const stored = queued;
      if (!stored) return;
      queued = null;
      pending.delete(self as PrefSync<unknown>);
      try {
        await prefsApi.set(key(), stored);
        if (!opts.keepLocalCopy) dropLocal();
      } catch {
        // Database unavailable: keep the value in the browser instead.
        keepLocal(stored);
      }
    },

    async reload(apply) {
      if (queued) return;
      try {
        const raw = (await prefsApi.get(key())) as Partial<StoredPref<unknown>> | null;
        if (!raw || typeof raw !== 'object' || !('value' in raw) || queued) return;
        const value = opts.parse(raw.value);
        if (value === null || JSON.stringify(value) === last) return;
        const stored = { at: Number(raw.at) || Date.now(), value };
        last = JSON.stringify(value);
        apply(value);
        if (opts.keepLocalCopy) keepLocal(stored);
      } catch {
        // Database unavailable: keep what is shown.
      }
    },

    async hydrate(apply) {
      let remote: StoredPref<T> | null = null;
      try {
        const raw = (await prefsApi.get(key())) as Partial<StoredPref<unknown>> | null;
        if (raw && typeof raw === 'object' && 'value' in raw) {
          const value = opts.parse(raw.value);
          if (value !== null) remote = { at: Number(raw.at) || 0, value };
        }
      } catch {
        return; // Database unavailable: the browser copy stays in use.
      }
      if (touched) return; // Changed since startup; that save is on its way.

      const local = opts.readLocal();
      const savedLocallyAt = localAt();
      if (remote && local !== null && remote.at === savedLocallyAt && JSON.stringify(remote.value) === JSON.stringify(local)) {
        return; // Same value in both places.
      }
      // Ties go to the browser copy: it is written first, and also when the
      // database write failed.
      if (remote && (local === null || remote.at > savedLocallyAt)) {
        last = JSON.stringify(remote.value);
        apply(remote.value);
        if (opts.keepLocalCopy) keepLocal(remote);
        else dropLocal();
        return;
      }
      if (local !== null) {
        // Newer in the browser, or only there (older versions): store it.
        queued = { at: savedLocallyAt || Date.now(), value: local };
        await self.flush();
      }
    },
  };
  return self;
}
