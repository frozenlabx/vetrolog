import { useState } from 'react';
import { AlertTriangle, Check, Copy, Download, KeyRound, Loader2 } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useCloudStore } from '@/stores/useCloudStore';

/** Splits "VLRK-XXXXX-XXXXX-…" into its groups for display. */
const groups = (key: string) => key.split('-').filter(Boolean);

function emergencyKit(key: string, email: string | undefined): string {
  return [
    'VetroLog Cloud — Emergency Kit',
    '',
    `Account: ${email ?? ''}`,
    `Created: ${new Date().toISOString().slice(0, 10)}`,
    '',
    'Recovery key:',
    key,
    '',
    'Keep this somewhere safe and private (a password manager or printed in a drawer).',
    'With it, you can get your encrypted data back on a new device if you lose all your devices.',
    'VetroLog cannot recover your data without it: we never see your keys.',
    '',
  ].join('\n');
}

/**
 * Shows a new recovery key once, then asks the user to type it back to prove
 * it was saved. Sync stays off until then.
 */
export function RecoveryKeyPanel({ recoveryKey }: { recoveryKey: string }) {
  const email = useCloudStore((s) => s.status.user?.email);
  const busy = useCloudStore((s) => s.busy);
  const confirm = useCloudStore((s) => s.confirmRecoveryKey);
  const [copied, setCopied] = useState(false);
  const [saved, setSaved] = useState(false);
  const [typed, setTyped] = useState('');

  const copy = async () => {
    try {
      await navigator.clipboard.writeText(recoveryKey);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      setCopied(false);
    }
  };

  const download = () => {
    const blob = new Blob([emergencyKit(recoveryKey, email)], { type: 'text/plain' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = 'VetroLog-Emergency-Kit.txt';
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  return (
    <div className="space-y-3">
      <div className="p-4 rounded-xl border border-amber-500/40 bg-amber-500/5 space-y-3">
        <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
          <KeyRound className="size-4 text-amber-400" />
          <span>Save your recovery key</span>
        </div>
        <p className="text-[11px] text-muted-foreground leading-relaxed">
          This is the only way back into your encrypted data if you lose all your devices. VetroLog can't reset it
          for you. It is shown only now.
        </p>
        <div className="grid grid-cols-4 gap-1.5 font-mono text-[11px] text-foreground select-all">
          {groups(recoveryKey).map((g, i) => (
            <span key={i} className="px-1.5 py-1 rounded-md bg-background border border-border/70 text-center">
              {g}
            </span>
          ))}
        </div>
        <div className="flex gap-2">
          <Button type="button" variant="outline" size="sm" onClick={copy} className="h-7 text-xs gap-1.5">
            {copied ? <Check className="size-3 text-emerald-400" /> : <Copy className="size-3" />}
            <span>{copied ? 'Copied' : 'Copy'}</span>
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={download} className="h-7 text-xs gap-1.5">
            <Download className="size-3" />
            <span>Download Emergency Kit</span>
          </Button>
        </div>
        <label className="flex items-center gap-2 text-[11px] text-foreground cursor-pointer">
          <input type="checkbox" checked={saved} onChange={(e) => setSaved(e.target.checked)} />
          <span>I saved my recovery key somewhere safe</span>
        </label>
      </div>

      {saved && (
        <ConfirmRecoveryForm
          typed={typed}
          setTyped={setTyped}
          busy={busy === 'confirm'}
          onSubmit={() => confirm(typed)}
          hint="Paste or type the key from where you saved it, to make sure it's correct."
        />
      )}
    </div>
  );
}

/** Asks for the recovery key (to confirm it was saved). */
export function ConfirmRecoveryForm({
  typed,
  setTyped,
  busy,
  onSubmit,
  hint,
}: {
  typed: string;
  setTyped: (v: string) => void;
  busy: boolean;
  onSubmit: () => void;
  hint: string;
}) {
  return (
    <form
      className="p-3 rounded-xl border border-border/70 bg-muted/20 space-y-2"
      onSubmit={(e) => {
        e.preventDefault();
        if (typed.trim()) onSubmit();
      }}
    >
      <p className="text-[11px] text-muted-foreground">{hint}</p>
      <Input
        value={typed}
        onChange={(e) => setTyped(e.target.value)}
        placeholder="VLRK-…"
        autoComplete="off"
        spellCheck={false}
        className="h-8 text-xs font-mono"
      />
      <div className="flex justify-end">
        <Button type="submit" size="sm" disabled={busy || !typed.trim()} className="h-7 text-xs gap-1.5">
          {busy && <Loader2 className="size-3 animate-spin" />}
          <span>Confirm recovery key</span>
        </Button>
      </div>
    </form>
  );
}

/** Lets a device in with the recovery key. */
export function RecoverForm({ onDone }: { onDone?: () => void }) {
  const busy = useCloudStore((s) => s.busy);
  const recover = useCloudStore((s) => s.recoverWithKey);
  const [typed, setTyped] = useState('');
  return (
    <form
      className="p-3 rounded-xl border border-border/70 bg-muted/20 space-y-2"
      onSubmit={async (e) => {
        e.preventDefault();
        if (typed.trim() && (await recover(typed))) onDone?.();
      }}
    >
      <div className="flex items-start gap-2 text-[11px] text-muted-foreground">
        <AlertTriangle className="size-3.5 text-amber-400 shrink-0 mt-0.5" />
        <span>
          Enter the recovery key from your Emergency Kit. Afterwards you'll get a new one, because this one was used.
        </span>
      </div>
      <Input
        value={typed}
        onChange={(e) => setTyped(e.target.value)}
        placeholder="VLRK-…"
        autoComplete="off"
        spellCheck={false}
        className="h-8 text-xs font-mono"
      />
      <div className="flex justify-end">
        <Button type="submit" size="sm" disabled={busy === 'recover' || !typed.trim()} className="h-7 text-xs gap-1.5">
          {busy === 'recover' && <Loader2 className="size-3 animate-spin" />}
          <span>Unlock with recovery key</span>
        </Button>
      </div>
    </form>
  );
}
