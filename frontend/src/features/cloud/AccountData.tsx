import { useState } from 'react';
import { Download, Loader2, Trash2 } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useCloudStore } from '@/stores/useCloudStore';

/** Download what VetroLog Cloud stores, or delete the cloud account. */
export function AccountData() {
  const email = useCloudStore((s) => s.status.user?.email ?? '');
  const busy = useCloudStore((s) => s.busy);
  const exportAccount = useCloudStore((s) => s.exportAccount);
  const deleteAccount = useCloudStore((s) => s.deleteAccount);
  const [deleting, setDeleting] = useState(false);
  const [typed, setTyped] = useState('');
  const [saved, setSaved] = useState(false);

  const matches = typed.trim().toLowerCase() === email.toLowerCase() && email !== '';

  return (
    <div className="space-y-2 pt-1 border-t border-border/60">
      <div className="flex items-center justify-between gap-2 text-[11px]">
        <span className="text-muted-foreground">{saved ? 'Saved.' : 'Your cloud data'}</span>
        <div className="flex gap-1.5">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-7 text-xs gap-1.5"
            disabled={busy === 'export'}
            onClick={async () => setSaved(await exportAccount())}
            title="Everything VetroLog Cloud stores about your account (contents stay encrypted)"
          >
            {busy === 'export' ? <Loader2 className="size-3 animate-spin" /> : <Download className="size-3" />}
            <span>Download</span>
          </Button>
          {!deleting && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 text-xs gap-1.5 text-rose-400 hover:text-rose-300 hover:bg-rose-500/10"
              onClick={() => setDeleting(true)}
            >
              <Trash2 className="size-3" />
              <span>Delete account</span>
            </Button>
          )}
        </div>
      </div>
      {deleting && (
        <div className="p-3 rounded-lg border border-destructive/40 bg-destructive/5 space-y-2">
          <p className="text-[11px] text-foreground leading-relaxed">
            This deletes your VetroLog Cloud account, its history and its devices, for good. Connections and queries on
            this device stay here; your other devices are signed out and keep what they have.
          </p>
          <Input
            value={typed}
            onChange={(e) => setTyped(e.target.value)}
            placeholder={`Type ${email} to confirm`}
            className="h-8 text-xs"
            autoComplete="off"
            spellCheck={false}
          />
          <div className="flex justify-end gap-1.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 text-xs"
              onClick={() => {
                setDeleting(false);
                setTyped('');
              }}
            >
              Cancel
            </Button>
            <Button
              type="button"
              variant="destructive"
              size="sm"
              className="h-7 text-xs gap-1.5"
              disabled={!matches || busy === 'deleteAccount'}
              onClick={async () => {
                if (await deleteAccount(typed)) {
                  setDeleting(false);
                  setTyped('');
                }
              }}
            >
              {busy === 'deleteAccount' && <Loader2 className="size-3 animate-spin" />}
              Delete my cloud account
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
