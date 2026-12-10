import * as AppBindings from '../../wailsjs/go/app/App';
import { apiFetch, isWailsApp } from './apiBridge';

/**
 * Preferences kept in VetroLog's local database (encrypted at rest), shared by
 * the desktop app and VS Code. Keys are fixed by the backend.
 */
export type PrefKey = 'workspace.desktop' | 'workspace.web' | 'settings.ai' | 'settings.appearance';

const failure = (err: unknown): Error =>
  err instanceof Error ? err : new Error(typeof err === 'string' ? err : String(err));

export const prefsApi = {
  /** The stored JSON value, or null if nothing is stored. */
  get: async (key: PrefKey): Promise<unknown> => {
    try {
      if (isWailsApp()) {
        const raw = await AppBindings.GetPreference(key);
        return raw ? JSON.parse(raw) : null;
      }
      const res = await apiFetch(`/api/prefs/${encodeURIComponent(key)}`);
      if (!res.ok) throw new Error(`Request failed (${res.status})`);
      const body = await res.json();
      return body?.value ?? null;
    } catch (err) {
      throw failure(err);
    }
  },

  set: async (key: PrefKey, value: unknown): Promise<void> => {
    const json = JSON.stringify(value);
    try {
      if (isWailsApp()) {
        await AppBindings.SetPreference(key, json);
        return;
      }
      const res = await apiFetch(`/api/prefs/${encodeURIComponent(key)}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: json,
      });
      if (!res.ok) throw new Error(`Request failed (${res.status})`);
    } catch (err) {
      throw failure(err);
    }
  },
};
