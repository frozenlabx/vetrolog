import { useEffect, useState } from 'react';
import { History, Loader2, RotateCcw, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { cloudApi, type CloudHistoryEntry, type CloudRecordKind } from '@/services/cloudApi';
import { errorMessage } from '@/services/savedQueriesApi';
import { useCloudStore } from '@/stores/useCloudStore';

interface HistoryDialogProps {
  kind: CloudRecordKind;
  id: string;
  /** What the record is called, for the title. */
  name: string;
  onClose: () => void;
  /** Called after a version was restored (reload what shows the record). */
  onRestored: () => void;
}

const when = (iso: string) => {
  const d = new Date(iso);
  const sameDay = d.toDateString() === new Date().toDateString();
  return sameDay ? `Today ${d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}` : d.toLocaleString();
};

/** One line describing a version, without secrets. */
function summary(kind: CloudRecordKind, data?: Record<string, unknown>): string {
  if (!data) return '';
  const str = (k: string) => (typeof data[k] === 'string' ? (data[k] as string) : '');
  if (kind === 'connection') {
    const host = str('host') ? `${str('host')}${data.port ? `:${data.port}` : ''}` : str('filePath');
    const parts = [str('name'), host, str('database') && `db ${str('database')}`, str('user') && `as ${str('user')}`];
    return parts.filter(Boolean).join(' · ');
  }
  if (kind === 'saved_query') {
    const first = str('query').trim().split('\n')[0];
    return [str('name'), first].filter(Boolean).join(' · ');
  }
  return JSON.stringify(data).slice(0, 120);
}

/** Earlier versions of a synced record, kept by VetroLog Cloud; restore one. */
export function HistoryDialog({ kind, id, name, onClose, onRestored }: HistoryDialogProps) {
  const [entries, setEntries] = useState<CloudHistoryEntry[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [restoring, setRestoring] = useState<number | null>(null);

  useEffect(() => {
    let live = true;
    cloudApi
      .history(kind, id)
      .then((h) => live && setEntries(h))
      .catch((err) => live && setError(errorMessage(err)));
    return () => {
      live = false;
    };
  }, [kind, id]);

  const restore = async (rev: number) => {
    setRestoring(rev);
    setError(null);
    try {
      await cloudApi.restoreVersion(kind, id, rev);
      onRestored();
      void useCloudStore.getState().syncNow();
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setRestoring(null);
    }
  };

  return (
    <div
      className="fixed inset-0 z-[60] flex items-center justify-center bg-black/60 backdrop-blur-xs p-4"
      onMouseDown={(e) => e.target === e.currentTarget && onClose()}
    >
      <div role="dialog" aria-label={`History of ${name}`} className="w-full max-w-lg rounded-xl border border-border bg-card shadow-2xl">
        <div className="flex items-center justify-between px-4 py-3 border-b border-border/70">
          <h2 className="text-sm font-semibold flex items-center gap-2 min-w-0">
            <History className="size-4 text-primary shrink-0" />
            <span className="truncate">History of {name}</span>
          </h2>
          <button type="button" onClick={onClose} className="p-1 rounded hover:bg-muted text-muted-foreground" aria-label="Close">
            <X className="size-4" />
          </button>
        </div>
        <div className="p-4 space-y-2 max-h-[60vh] overflow-y-auto">
          {error && <p className="text-xs text-destructive">{error}</p>}
          {!entries && !error && (
            <div className="flex justify-center py-6 text-muted-foreground">
              <Loader2 className="size-4 animate-spin" />
            </div>
          )}
          {entries?.length === 0 && (
            <p className="text-xs text-muted-foreground">No history yet: versions are kept from the first time this syncs.</p>
          )}
          {entries?.map((h, i) => (
            <div key={h.rev} className="p-2.5 rounded-lg border border-border/50 bg-muted/20 flex items-center justify-between gap-3">
              <div className="min-w-0">
                <div className="text-[11px] text-foreground">
                  {when(h.at)}
                  {h.device && <span className="text-muted-foreground"> · {h.device}</span>}
                  {i === 0 && <span className="ml-1.5 px-1.5 py-0.5 rounded bg-primary/10 text-primary text-[10px]">Current</span>}
                </div>
                <div className="text-[11px] text-muted-foreground truncate font-mono">
                  {h.deleted ? 'Deleted' : h.unreadable ? "Can't be read on this device" : summary(kind, h.data)}
                </div>
              </div>
              {i > 0 && h.data && (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-7 text-xs gap-1.5 shrink-0"
                  disabled={restoring !== null}
                  onClick={() => restore(h.rev)}
                >
                  {restoring === h.rev ? <Loader2 className="size-3 animate-spin" /> : <RotateCcw className="size-3" />}
                  <span>Restore</span>
                </Button>
              )}
            </div>
          ))}
        </div>
        <p className="px-4 pb-3 text-[10px] text-muted-foreground">
          Restoring keeps this history and updates your other devices. File paths set on this device stay as they are.
        </p>
      </div>
    </div>
  );
}
