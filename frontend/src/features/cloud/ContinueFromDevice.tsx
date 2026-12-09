import { useEffect, useRef, useState } from 'react';
import { Laptop, Monitor } from 'lucide-react';
import { cloudApi, type CloudWorkspace } from '@/services/cloudApi';
import { useCloudStore } from '@/stores/useCloudStore';
import { usePlaygroundStore } from '@/stores/usePlaygroundStore';
import { useDatabaseStore } from '@/stores/useDatabaseStore';

const ago = (ms: number) => {
  const m = Math.round((Date.now() - ms) / 60000);
  if (m < 1) return 'just now';
  if (m < 60) return `${m} min ago`;
  const h = Math.round(m / 60);
  if (h < 24) return `${h} h ago`;
  return new Date(ms).toLocaleDateString();
};

const appName = (surface: CloudWorkspace['surface']) => (surface === 'web' ? 'VS Code' : 'desktop app');

/**
 * "Continue from <device>": opens the tabs that were open on another of the
 * user's devices (synced by VetroLog Cloud) as new tabs here.
 */
export function ContinueFromDevice() {
  const ready = useCloudStore((s) => s.status.sync.ready);
  const changes = useCloudStore((s) => s.status.sync.changes);
  const lastSyncAt = useCloudStore((s) => s.status.sync.lastSyncAt);
  const addTab = usePlaygroundStore((s) => s.addTab);
  const [list, setList] = useState<CloudWorkspace[]>([]);
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!ready) {
      setList([]);
      return;
    }
    cloudApi.workspaces().then(setList).catch(() => {});
  }, [ready, changes, lastSyncAt]);

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener('mousedown', close);
    return () => window.removeEventListener('mousedown', close);
  }, [open]);

  if (list.length === 0) return null;

  const openTabs = (w: CloudWorkspace) => {
    const known = new Set(useDatabaseStore.getState().databases.map((d) => d.id));
    let activeId = '';
    w.tabs.forEach((t, i) => {
      const id = addTab(t.query, t.title, t.databaseId && known.has(t.databaseId) ? t.databaseId : undefined);
      if (i === w.active) activeId = id;
    });
    if (activeId) usePlaygroundStore.getState().setActiveTabId(activeId);
    setOpen(false);
  };

  return (
    <div ref={ref} className="relative shrink-0 ml-1">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="h-6 px-1.5 flex items-center gap-1 rounded-sm hover:bg-muted text-muted-foreground hover:text-foreground border border-border/40 bg-card/40 text-[10px]"
        title="Continue from another device"
      >
        <Laptop className="size-3.5" />
        <span className="hidden md:inline">Continue from…</span>
      </button>
      {open && (
        <div className="absolute left-0 top-7 z-50 w-72 rounded-lg border border-border bg-popover shadow-xl p-1.5 space-y-1">
          <p className="px-2 py-1 text-[10px] text-muted-foreground">Open the tabs from another of your devices</p>
          {list.map((w) => (
            <button
              key={`${w.deviceId}/${w.surface}`}
              type="button"
              onClick={() => openTabs(w)}
              className="w-full text-left px-2 py-1.5 rounded-md hover:bg-muted flex items-start gap-2"
            >
              <Monitor className="size-3.5 mt-0.5 text-primary shrink-0" />
              <span className="min-w-0">
                <span className="block text-xs text-foreground truncate">
                  {w.deviceName} <span className="text-muted-foreground">({appName(w.surface)})</span>
                </span>
                <span className="block text-[10px] text-muted-foreground truncate">
                  {w.tabs.length} {w.tabs.length === 1 ? 'tab' : 'tabs'} · {ago(w.savedAt)}
                  {w.omitted ? ` · ${w.omitted} too large to sync` : ''}
                </span>
              </span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
