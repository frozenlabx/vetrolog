import { cloudApi } from '@/services/cloudApi';
import { useCloudStore } from '@/stores/useCloudStore';
import { useConnectionManagerStore } from '@/stores/useConnectionManagerStore';
import { useSavedQueriesStore } from '@/stores/useSavedQueriesStore';
import { reloadThemePref } from '@/stores/useThemeStore';

/** How often the (local, free) sync status is read while the window is visible. */
const POLL_MS = 10_000;

/**
 * Keeps the UI current while cloud sync runs in the background: when changes
 * from other devices arrive, the lists that show them are reloaded. Reads
 * only the local status, so it never wakes the cloud server. Returns a stop
 * function.
 */
export function watchCloudSync(): () => void {
  let seen: number | null = null;
  let stopped = false;

  const check = async () => {
    if (stopped || document.visibilityState === 'hidden') return;
    let status;
    try {
      status = await cloudApi.status();
    } catch {
      return;
    }
    if (!status.available) return;
    const prev = useCloudStore.getState().status;
    // Keep the store's view current without clobbering a richer refresh.
    if (prev.sync.lastSyncAt !== status.sync.lastSyncAt || prev.sync.syncing !== status.sync.syncing || prev.sync.lastError !== status.sync.lastError) {
      useCloudStore.setState({ status: { ...prev, sync: status.sync, offline: status.offline } });
    }
    const changes = status.sync.changes;
    if (seen !== null && changes > seen) {
      void useConnectionManagerStore.getState().loadSavedConnections();
      if (useSavedQueriesStore.getState().loaded) void useSavedQueriesStore.getState().load();
      void reloadThemePref();
    }
    seen = changes;
  };

  void check();
  const timer = setInterval(check, POLL_MS);
  const onVisible = () => {
    if (document.visibilityState === 'visible') void check();
  };
  document.addEventListener('visibilitychange', onVisible);
  return () => {
    stopped = true;
    clearInterval(timer);
    document.removeEventListener('visibilitychange', onVisible);
  };
}
