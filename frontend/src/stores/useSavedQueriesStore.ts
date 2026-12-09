import { create } from 'zustand';
import { errorMessage, savedQueriesApi, type SavedQuery, type SavedQueryInput } from '@/services/savedQueriesApi';

interface SavedQueriesState {
  queries: SavedQuery[];
  loaded: boolean;
  loading: boolean;
  error: string | null;
  load: () => Promise<void>;
  /** Saves and returns the stored query; throws a user-readable message on failure. */
  save: (q: SavedQueryInput) => Promise<SavedQuery>;
  remove: (id: string) => Promise<void>;
}

const byFolderThenName = (a: SavedQuery, b: SavedQuery) =>
  a.folder.localeCompare(b.folder, undefined, { sensitivity: 'base' }) ||
  a.name.localeCompare(b.name, undefined, { sensitivity: 'base' });

export const useSavedQueriesStore = create<SavedQueriesState>((set, get) => ({
  queries: [],
  loaded: false,
  loading: false,
  error: null,

  load: async () => {
    if (get().loading) return;
    set({ loading: true, error: null });
    try {
      const queries = await savedQueriesApi.list();
      set({ queries: [...queries].sort(byFolderThenName), loaded: true, loading: false });
    } catch (err) {
      set({ error: errorMessage(err), loading: false, loaded: true });
    }
  },

  save: async (q) => {
    try {
      const saved = await savedQueriesApi.save(q);
      set((s) => ({
        queries: [...s.queries.filter((x) => x.id !== saved.id), saved].sort(byFolderThenName),
        error: null,
      }));
      return saved;
    } catch (err) {
      throw new Error(errorMessage(err), { cause: err });
    }
  },

  remove: async (id) => {
    const before = get().queries;
    set({ queries: before.filter((q) => q.id !== id) }); // optimistic
    try {
      await savedQueriesApi.remove(id);
    } catch (err) {
      set({ queries: before, error: errorMessage(err) });
    }
  },
}));
