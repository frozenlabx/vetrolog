import { useEffect, useState } from 'react';
import { CheckCircle2, CloudOff, Loader2, RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { useCloudStore } from '@/stores/useCloudStore';

function ago(iso: string, now: number): string {
  const s = Math.max(0, Math.round((now - new Date(iso).getTime()) / 1000));
  if (s < 10) return 'just now';
  if (s < 60) return `${s} seconds ago`;
  const m = Math.round(s / 60);
  if (m < 60) return m === 1 ? '1 minute ago' : `${m} minutes ago`;
  const h = Math.round(m / 60);
  if (h < 24) return h === 1 ? '1 hour ago' : `${h} hours ago`;
  return new Date(iso).toLocaleString();
}

/** What sync is doing, with a "Sync now" button. */
export function SyncStatusCard() {
  const sync = useCloudStore((s) => s.status.sync);
  const offline = useCloudStore((s) => s.status.offline);
  const busy = useCloudStore((s) => s.busy === 'sync');
  const syncNow = useCloudStore((s) => s.syncNow);
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 15_000);
    return () => clearInterval(t);
  }, []);

  const syncing = busy || sync.syncing;
  const paused = !syncing && (offline || !!sync.lastError);

  let icon = <CheckCircle2 className="size-3.5 text-emerald-500" />;
  let line = sync.lastSyncAt ? `Synced ${ago(sync.lastSyncAt, now)}` : 'Waiting for the first sync…';
  if (syncing) {
    icon = <Loader2 className="size-3.5 animate-spin text-primary" />;
    line = 'Syncing…';
  } else if (paused) {
    icon = <CloudOff className="size-3.5 text-amber-500" />;
    line = 'Sync paused. Your data is safe on this device and syncs again automatically.';
  }

  return (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[11px] text-foreground flex items-center gap-1.5 min-w-0">
          {icon}
          <span className="truncate">{line}</span>
        </span>
        <Button type="button" variant="outline" size="sm" className="h-7 text-xs gap-1.5 shrink-0" onClick={syncNow} disabled={syncing}>
          <RefreshCw className={`size-3 ${syncing ? 'animate-spin' : ''}`} />
          <span>Sync now</span>
        </Button>
      </div>
      {paused && sync.lastError && !offline && (
        <p className="text-[10px] text-muted-foreground break-words">Last problem: {sync.lastError}</p>
      )}
    </div>
  );
}
