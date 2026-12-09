import { useState } from 'react';
import {
  AlertTriangle,
  Check,
  Laptop,
  Loader2,
  Monitor,
  Pencil,
  ShieldAlert,
  ShieldCheck,
  Trash2,
  X,
} from 'lucide-react';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import type { CloudDevice } from '@/services/cloudApi';
import { useCloudStore } from '@/stores/useCloudStore';

const platformName: Record<string, string> = { darwin: 'macOS', windows: 'Windows', linux: 'Linux' };
const surfaceName: Record<string, string> = { desktop: 'Desktop app', vscode: 'VS Code' };

function lastSeen(iso: string): string {
  const t = Date.parse(iso);
  if (!t) return '';
  const mins = Math.round((Date.now() - t) / 60000);
  if (mins < 2) return 'active now';
  if (mins < 60) return `${mins} min ago`;
  const hours = Math.round(mins / 60);
  if (hours < 48) return `${hours} h ago`;
  return new Date(t).toLocaleDateString();
}

/** The security code, large and grouped, for comparing across screens. */
export function SecurityCode({ code }: { code: string }) {
  return (
    <div className="flex gap-2 justify-center font-mono text-base font-semibold tracking-wider text-foreground">
      {code.split(' ').map((g, i) => (
        <span key={i} className="px-2 py-1 rounded-md bg-background border border-border/70">
          {g}
        </span>
      ))}
    </div>
  );
}

function ApprovePanel({ device, onClose }: { device: CloudDevice; onClose: () => void }) {
  const busy = useCloudStore((s) => s.busy === `device:${device.id}`);
  const approve = useCloudStore((s) => s.approveDevice);
  const deny = useCloudStore((s) => s.denyDevice);
  return (
    <div className="mt-2 p-3 rounded-lg border border-primary/40 bg-primary/5 space-y-2.5">
      <p className="text-[11px] text-muted-foreground leading-relaxed">
        On <strong className="text-foreground">{device.name}</strong>, VetroLog shows a security code. Approve only if
        it is exactly this one:
      </p>
      <SecurityCode code={device.fingerprint} />
      <p className="text-[10px] text-muted-foreground">
        Approving gives that device the keys to your encrypted data. If the codes differ or you don't recognize the
        device, deny it.
      </p>
      <div className="flex justify-end gap-2">
        <Button type="button" variant="ghost" size="sm" onClick={onClose} className="h-7 text-xs" disabled={busy}>
          Not now
        </Button>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={async () => {
            await deny(device.id);
            onClose();
          }}
          className="h-7 text-xs gap-1.5 border-destructive/40 text-destructive hover:bg-destructive/10"
        >
          <X className="size-3" />
          <span>Deny</span>
        </Button>
        <Button
          type="button"
          size="sm"
          disabled={busy}
          onClick={async () => {
            if (await approve(device.id, device.fingerprint)) onClose();
          }}
          className="h-7 text-xs gap-1.5"
        >
          {busy ? <Loader2 className="size-3 animate-spin" /> : <Check className="size-3" />}
          <span>Codes match — approve</span>
        </Button>
      </div>
    </div>
  );
}

function RevokedChecklist({ name, onClose }: { name: string; onClose: () => void }) {
  return (
    <div className="mt-2 p-3 rounded-lg border border-amber-500/40 bg-amber-500/5 space-y-2 text-[11px]">
      <div className="flex items-center gap-1.5 font-semibold text-foreground">
        <ShieldAlert className="size-3.5 text-amber-400" />
        <span>{name} was removed</span>
      </div>
      <p className="text-muted-foreground leading-relaxed">
        It can no longer sign in or receive new data. It may still hold copies of what it already synced, so if it was
        lost or stolen:
      </p>
      <ul className="list-disc pl-4 space-y-0.5 text-muted-foreground">
        <li>Change the passwords of the databases saved in VetroLog.</li>
        <li>Rotate any SSH keys or certificates those connections use.</li>
      </ul>
      <div className="flex justify-end">
        <Button type="button" size="sm" onClick={onClose} className="h-7 text-xs">
          Done
        </Button>
      </div>
    </div>
  );
}

function DeviceRow({ device, onRemoved }: { device: CloudDevice; onRemoved: (name: string) => void }) {
  const busy = useCloudStore((s) => s.busy === `device:${device.id}`);
  const revoke = useCloudStore((s) => s.revokeDevice);
  const rename = useCloudStore((s) => s.renameDevice);
  const [mode, setMode] = useState<'idle' | 'approve' | 'rename' | 'confirmRemove'>(
    device.status === 'pending' ? 'approve' : 'idle'
  );
  const [name, setName] = useState(device.name);

  const Icon = device.surface === 'vscode' ? Monitor : Laptop;
  return (
    <div
      className={`p-3 rounded-lg border ${
        device.keyChanged
          ? 'border-destructive/50 bg-destructive/5'
          : device.status === 'pending'
            ? 'border-primary/40 bg-primary/5'
            : 'border-border/70 bg-muted/20'
      }`}
    >
      <div className="flex items-center gap-2.5">
        <Icon className="size-4 text-muted-foreground shrink-0" />
        <div className="min-w-0 flex-1">
          {mode === 'rename' ? (
            <form
              className="flex gap-1.5"
              onSubmit={async (e) => {
                e.preventDefault();
                if (await rename(device.id, name)) setMode('idle');
              }}
            >
              <Input value={name} onChange={(e) => setName(e.target.value)} className="h-7 text-xs" autoFocus maxLength={60} />
              <Button type="submit" size="sm" className="h-7 text-xs" disabled={busy || !name.trim()}>
                Save
              </Button>
              <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={() => setMode('idle')}>
                Cancel
              </Button>
            </form>
          ) : (
            <div className="flex items-center gap-1.5 text-xs font-medium text-foreground">
              <span className="truncate">{device.name}</span>
              {device.current && (
                <Badge variant="outline" className="text-[9px] bg-emerald-500/10 text-emerald-400 border-emerald-500/30">
                  This device
                </Badge>
              )}
              {device.status === 'pending' && (
                <Badge variant="outline" className="text-[9px] bg-primary/10 text-primary border-primary/30">
                  Waiting for approval
                </Badge>
              )}
              {device.keyChanged && (
                <Badge variant="outline" className="text-[9px] bg-destructive/10 text-destructive border-destructive/30">
                  Security code changed
                </Badge>
              )}
            </div>
          )}
          <div className="text-[10px] text-muted-foreground">
            {[platformName[device.platform] ?? device.platform, surfaceName[device.surface] ?? device.surface, lastSeen(device.lastSeenAt)]
              .filter(Boolean)
              .join(' · ')}
          </div>
        </div>
        {mode === 'idle' && device.status === 'active' && (
          <div className="flex gap-1 shrink-0">
            <Button type="button" variant="ghost" size="icon-sm" title="Rename" onClick={() => setMode('rename')} className="size-7">
              <Pencil className="size-3" />
            </Button>
            {!device.current && (
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                title="Remove this device"
                onClick={() => setMode('confirmRemove')}
                className="size-7 text-destructive hover:bg-destructive/10"
              >
                <Trash2 className="size-3" />
              </Button>
            )}
          </div>
        )}
        {mode === 'idle' && device.status === 'pending' && (
          <Button type="button" size="sm" className="h-7 text-xs" onClick={() => setMode('approve')}>
            Review
          </Button>
        )}
      </div>

      {device.keyChanged && mode === 'idle' && (
        <p className="mt-2 text-[10px] text-destructive flex items-start gap-1.5">
          <AlertTriangle className="size-3 shrink-0 mt-0.5" />
          <span>
            The server reports different keys for this device than before, so VetroLog ignores it. Remove it unless you
            know why this happened.
          </span>
        </p>
      )}
      {mode === 'approve' && <ApprovePanel device={device} onClose={() => setMode('idle')} />}
      {mode === 'confirmRemove' && (
        <div className="mt-2 p-3 rounded-lg border border-destructive/40 bg-destructive/5 space-y-2">
          <p className="text-[11px] text-muted-foreground">
            Remove <strong className="text-foreground">{device.name}</strong> from your account? It will be signed out
            and stop receiving your data.
          </p>
          <div className="flex justify-end gap-2">
            <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={() => setMode('idle')} disabled={busy}>
              Cancel
            </Button>
            <Button
              type="button"
              variant="destructive"
              size="sm"
              className="h-7 text-xs gap-1.5"
              disabled={busy}
              onClick={async () => {
                const hadKeys = await revoke(device.id);
                setMode('idle');
                if (hadKeys) onRemoved(device.name);
              }}
            >
              {busy && <Loader2 className="size-3 animate-spin" />}
              <span>Remove device</span>
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}

/** The account's devices: pending ones first, to review. */
export function DevicesList() {
  const devices = useCloudStore((s) => s.devices);
  const [removed, setRemoved] = useState<string | null>(null);
  const shown = devices.filter((d) => d.status !== 'revoked');
  return (
    <div className="space-y-2">
      <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
        <ShieldCheck className="size-3.5 text-emerald-400" />
        <span>Devices</span>
      </div>
      {removed && <RevokedChecklist name={removed} onClose={() => setRemoved(null)} />}
      {shown.map((d) => (
        <DeviceRow key={d.id} device={d} onRemoved={setRemoved} />
      ))}
    </div>
  );
}
