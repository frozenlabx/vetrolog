import { useEffect, useState } from 'react';
import { AlertTriangle, History, Loader2 } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { cloudApi, type CloudConflict } from '@/services/cloudApi';
import { errorMessage } from '@/services/savedQueriesApi';
import { useCloudStore } from '@/stores/useCloudStore';
import { useConnectionManagerStore } from '@/stores/useConnectionManagerStore';
import { useSavedQueriesStore } from '@/stores/useSavedQueriesStore';

/** Saved queries whose SQL two devices changed at once: both versions kept. */
export function ConflictsList() {
  const count = useCloudStore((s) => s.status.sync.conflicts);
  const [list, setList] = useState<CloudConflict[]>([]);

  useEffect(() => {
    if (count > 0) cloudApi.conflicts().then(setList).catch(() => {});
    else setList([]);
  }, [count]);

  if (list.length === 0) return null;
  const dismiss = async (id: string) => {
    setList((l) => l.filter((c) => c.id !== id));
    await cloudApi.dismissConflict(id).catch(() => {});
    cloudApi.status().then((status) => useCloudStore.setState({ status })).catch(() => {});
  };

  return (
    <div className="p-3 rounded-lg border border-amber-500/30 bg-amber-500/5 space-y-2">
      <p className="text-[11px] text-foreground flex items-center gap-1.5">
        <AlertTriangle className="size-3.5 text-amber-500" />
        Changed on two devices at once. Both versions are in Saved Queries; keep the one you want.
      </p>
      {list.map((c) => (
        <div key={c.id} className="flex items-center justify-between gap-2 text-[11px]">
          <span className="truncate font-medium">{c.name}</span>
          <button type="button" onClick={() => dismiss(c.id)} className="text-muted-foreground underline shrink-0 cursor-pointer">
            Dismiss
          </button>
        </div>
      ))}
    </div>
  );
}

const presets = [
  { label: '1 hour ago', ms: 60 * 60 * 1000 },
  { label: 'Yesterday at this time', ms: 24 * 60 * 60 * 1000 },
  { label: '1 week ago', ms: 7 * 24 * 60 * 60 * 1000 },
  { label: '30 days ago', ms: 30 * 24 * 60 * 60 * 1000 },
];

/** Bring back connections and saved queries as they were at a moment. */
export function RestorePoint() {
  const [choice, setChoice] = useState(0);
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<string | null>(null);

  const restore = async () => {
    setBusy(true);
    setResult(null);
    try {
      const n = await cloudApi.restoreSnapshot(new Date(Date.now() - presets[choice].ms));
      setResult(n === 0 ? 'Nothing to restore: everything already matches.' : `Restored ${n} ${n === 1 ? 'item' : 'items'}.`);
      void useConnectionManagerStore.getState().loadSavedConnections();
      if (useSavedQueriesStore.getState().loaded) void useSavedQueriesStore.getState().load();
      void useCloudStore.getState().syncNow();
    } catch (err) {
      setResult(errorMessage(err));
    } finally {
      setBusy(false);
      setConfirming(false);
    }
  };

  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between gap-2 text-[11px]">
        <span className="text-muted-foreground flex items-center gap-1.5">
          <History className="size-3.5" />
          Restore from
        </span>
        <div className="flex items-center gap-1.5">
          <select
            value={choice}
            onChange={(e) => {
              setChoice(Number(e.target.value));
              setConfirming(false);
              setResult(null);
            }}
            className="h-7 rounded-md border border-border bg-background px-2 text-xs"
          >
            {presets.map((p, i) => (
              <option key={p.label} value={i}>
                {p.label}
              </option>
            ))}
          </select>
          {!confirming && (
            <Button type="button" variant="outline" size="sm" className="h-7 text-xs" onClick={() => setConfirming(true)}>
              Restore…
            </Button>
          )}
        </div>
      </div>
      {confirming && (
        <div className="p-2.5 rounded-lg border border-border/70 bg-muted/30 space-y-2">
          <p className="text-[11px] text-muted-foreground">
            Connections and saved queries changed or deleted since {presets[choice].label.toLowerCase()} go back to how they
            were then, on all your devices. Anything created since is kept, and you can undo this from each item's history.
          </p>
          <div className="flex justify-end gap-1.5">
            <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={() => setConfirming(false)}>
              Cancel
            </Button>
            <Button type="button" size="sm" className="h-7 text-xs gap-1.5" onClick={restore} disabled={busy}>
              {busy && <Loader2 className="size-3 animate-spin" />}
              Restore
            </Button>
          </div>
        </div>
      )}
      {result && <p className="text-[11px] text-muted-foreground">{result}</p>}
    </div>
  );
}
