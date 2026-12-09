import { useEffect, useMemo, useState } from 'react';
import { Bookmark, Folder, History, Loader2, Search, Trash2, X } from 'lucide-react';
import { useSavedQueriesStore } from '@/stores/useSavedQueriesStore';
import { useCloudStore } from '@/stores/useCloudStore';
import { HistoryDialog } from '@/features/cloud/HistoryDialog';
import type { SavedQuery } from '@/services/savedQueriesApi';

interface SavedQueriesPanelProps {
  /** Open the query (e.g. in a new editor tab). */
  onOpen: (q: SavedQuery) => void;
}

const formatWhen = (ms: number) => {
  const d = new Date(ms);
  const sameDay = d.toDateString() === new Date().toDateString();
  return sameDay ? d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : d.toLocaleDateString();
};

/** Saved queries grouped by folder, with search; click to open, trash to delete. */
export function SavedQueriesPanel({ onOpen }: SavedQueriesPanelProps) {
  const queries = useSavedQueriesStore((s) => s.queries);
  const loaded = useSavedQueriesStore((s) => s.loaded);
  const loading = useSavedQueriesStore((s) => s.loading);
  const error = useSavedQueriesStore((s) => s.error);
  const load = useSavedQueriesStore((s) => s.load);
  const remove = useSavedQueriesStore((s) => s.remove);

  const [search, setSearch] = useState('');
  const [confirmId, setConfirmId] = useState<string | null>(null);
  const syncReady = useCloudStore((s) => s.status.sync.ready);
  const [historyOf, setHistoryOf] = useState<SavedQuery | null>(null);

  useEffect(() => {
    if (!loaded) void load();
  }, [loaded, load]);

  const groups = useMemo(() => {
    const term = search.trim().toLowerCase();
    const match = (q: SavedQuery) =>
      !term ||
      q.name.toLowerCase().includes(term) ||
      q.folder.toLowerCase().includes(term) ||
      q.description.toLowerCase().includes(term) ||
      q.query.toLowerCase().includes(term);
    const map = new Map<string, SavedQuery[]>();
    for (const q of queries.filter(match)) {
      const list = map.get(q.folder) ?? [];
      list.push(q);
      map.set(q.folder, list);
    }
    return [...map.entries()];
  }, [queries, search]);

  return (
    <div className="flex-1 min-h-0 flex flex-col">
      {historyOf && (
        <HistoryDialog
          kind="saved_query"
          id={historyOf.id}
          name={historyOf.name}
          onClose={() => setHistoryOf(null)}
          onRestored={() => void load()}
        />
      )}
      <div className="px-4 pt-3 pb-2 shrink-0">
        <div className="relative">
          <Search className="size-3 absolute left-2 top-1/2 -translate-y-1/2 text-muted-foreground pointer-events-none" />
          <input
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Search saved queries…"
            className="h-7 w-full pl-7 pr-7 rounded-md bg-muted/40 border border-border/50 text-xs outline-none focus:border-primary/60"
          />
          {search && (
            <button
              type="button"
              onClick={() => setSearch('')}
              className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
              aria-label="Clear search"
            >
              <X className="size-3" />
            </button>
          )}
        </div>
      </div>

      <div className="flex-1 overflow-auto px-4 pb-4 space-y-3">
        {error && (
          <div role="alert" className="p-2.5 rounded-md border border-destructive/30 bg-destructive/10 text-xs text-red-400">
            {error}{' '}
            <button type="button" onClick={() => void load()} className="underline">
              Try again
            </button>
          </div>
        )}

        {!loaded || (loading && queries.length === 0) ? (
          <div className="py-12 flex justify-center text-muted-foreground">
            <Loader2 className="size-4 animate-spin" />
          </div>
        ) : queries.length === 0 ? (
          <div className="py-12 text-center text-xs text-muted-foreground space-y-1.5">
            <Bookmark className="size-6 mx-auto opacity-40" />
            <p>No saved queries yet.</p>
            <p>
              Press <kbd className="px-1 rounded border border-border">⌘/Ctrl S</kbd> in the editor to save one.
            </p>
          </div>
        ) : groups.length === 0 ? (
          <div className="py-12 text-center text-xs text-muted-foreground">No saved queries match “{search}”.</div>
        ) : (
          groups.map(([folder, list]) => (
            <section key={folder || '(none)'} className="space-y-1.5">
              {folder && (
                <h4 className="flex items-center gap-1.5 text-[11px] font-semibold text-muted-foreground uppercase tracking-wide">
                  <Folder className="size-3" />
                  {folder}
                </h4>
              )}
              {list.map((q) => (
                <div
                  key={q.id}
                  role="button"
                  tabIndex={0}
                  onClick={() => onOpen(q)}
                  onKeyDown={(e) => e.key === 'Enter' && onOpen(q)}
                  className="p-2.5 rounded-lg border border-border/50 bg-card/40 hover:bg-muted/40 cursor-pointer transition-colors group"
                  title="Open in a new query tab"
                >
                  <div className="flex items-center justify-between gap-3">
                    <span className="text-xs font-medium truncate group-hover:text-primary">{q.name}</span>
                    <div className="flex items-center gap-2 shrink-0 text-[10px] text-muted-foreground">
                      <span>{formatWhen(q.updatedAt)}</span>
                      {confirmId === q.id ? (
                        <span className="flex items-center gap-1" onClick={(e) => e.stopPropagation()}>
                          <button
                            type="button"
                            onClick={() => {
                              setConfirmId(null);
                              void remove(q.id);
                            }}
                            className="px-1.5 py-0.5 rounded bg-destructive/15 text-red-400 hover:bg-destructive/25"
                          >
                            Delete
                          </button>
                          <button type="button" onClick={() => setConfirmId(null)} className="px-1 hover:text-foreground">
                            Cancel
                          </button>
                        </span>
                      ) : (
                        <>
                        {syncReady && (
                          <button
                            type="button"
                            onClick={(e) => {
                              e.stopPropagation();
                              setHistoryOf(q);
                            }}
                            className="opacity-0 group-hover:opacity-100 focus:opacity-100 p-0.5 hover:text-foreground"
                            aria-label={`History of ${q.name}`}
                            title="Earlier versions"
                          >
                            <History className="size-3" />
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={(e) => {
                            e.stopPropagation();
                            setConfirmId(q.id);
                          }}
                          className="opacity-0 group-hover:opacity-100 focus:opacity-100 p-0.5 hover:text-red-400"
                          aria-label={`Delete ${q.name}`}
                        >
                          <Trash2 className="size-3" />
                        </button>
                        </>
                      )}
                    </div>
                  </div>
                  {q.description && <p className="mt-0.5 text-[11px] text-muted-foreground truncate">{q.description}</p>}
                  <p className="mt-1 font-mono text-[11px] text-muted-foreground/80 truncate">{q.query.trim().split('\n')[0]}</p>
                </div>
              ))}
            </section>
          ))
        )}
      </div>
    </div>
  );
}
