import * as AppBindings from '../../wailsjs/go/app/App';
import { localstore } from '../../wailsjs/go/models';
import { apiFetch, isWailsApp } from './apiBridge';

export interface SavedQuery {
  id: string;
  name: string;
  folder: string;
  description: string;
  query: string;
  createdAt: number;
  updatedAt: number;
}

export type SavedQueryInput = Pick<SavedQuery, 'name' | 'folder' | 'description' | 'query'> & { id?: string };

/** Wails rejects with plain strings, fetch with Error objects. */
export const errorMessage = (err: unknown): string =>
  typeof err === 'string' ? err : err instanceof Error ? err.message : String(err);

async function jsonOrThrow<T>(res: Response): Promise<T> {
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error((body && typeof body.error === 'string' && body.error) || `Request failed (${res.status})`);
  }
  return body as T;
}

const toBinding = (q: SavedQueryInput) =>
  localstore.SavedQuery.createFrom({ ...q, id: q.id ?? '', createdAt: 0, updatedAt: 0 });

/** Saved queries live in VetroLog's local database (desktop and web mode). */
export const savedQueriesApi = {
  list: async (): Promise<SavedQuery[]> => {
    if (isWailsApp()) return (await AppBindings.ListSavedQueries()) ?? [];
    return jsonOrThrow<SavedQuery[]>(await apiFetch('/api/saved-queries'));
  },

  save: async (q: SavedQueryInput): Promise<SavedQuery> => {
    if (isWailsApp()) return AppBindings.SaveSavedQuery(toBinding(q));
    return jsonOrThrow<SavedQuery>(
      await apiFetch('/api/saved-queries/save', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ...q, id: q.id ?? '' }),
      })
    );
  },

  remove: async (id: string): Promise<void> => {
    if (isWailsApp()) return AppBindings.DeleteSavedQuery(id);
    await jsonOrThrow<unknown>(
      await apiFetch('/api/saved-queries/delete', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id }),
      })
    );
  },
};
