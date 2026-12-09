import { useEffect, useState } from 'react';
import { Cloud, CloudOff, KeyRound, Loader2, Lock, LogOut, RefreshCw, ShieldCheck, Smartphone } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { useCloudStore } from '@/stores/useCloudStore';
import { DevicesList, SecurityCode } from './DevicesList';
import { ConfirmRecoveryForm, RecoverForm, RecoveryKeyPanel } from './RecoveryKeyPanel';
import { SyncStatusCard } from './SyncStatusCard';
import { ConflictsList, RestorePoint } from './SyncExtras';
import { AccountData } from './AccountData';

function Card({ children, tone = 'muted' }: { children: React.ReactNode; tone?: 'muted' | 'ok' | 'primary' }) {
  const cls =
    tone === 'ok'
      ? 'border-emerald-500/30 bg-emerald-500/5'
      : tone === 'primary'
        ? 'border-primary/30 bg-primary/5'
        : 'border-border/70 bg-muted/20';
  return <div className={`p-4 rounded-xl border space-y-3 ${cls}`}>{children}</div>;
}

function Title({ icon: Icon, children }: { icon: typeof Cloud; children: React.ReactNode }) {
  return (
    <h3 className="text-xs font-semibold text-foreground flex items-center gap-1.5">
      <Icon className="size-3.5 text-primary" />
      <span>{children}</span>
    </h3>
  );
}

const Text = ({ children }: { children: React.ReactNode }) => (
  <p className="text-[11px] text-muted-foreground leading-relaxed">{children}</p>
);

/** VetroLog Cloud: sign-in, encryption setup, recovery key and devices. */
export function CloudSection() {
  const status = useCloudStore((s) => s.status);
  const busy = useCloudStore((s) => s.busy);
  const error = useCloudStore((s) => s.error);
  const recoveryKey = useCloudStore((s) => s.recoveryKey);
  const load = useCloudStore((s) => s.load);
  const refresh = useCloudStore((s) => s.refresh);
  const loadDevices = useCloudStore((s) => s.loadDevices);
  const signIn = useCloudStore((s) => s.signIn);
  const cancelSignIn = useCloudStore((s) => s.cancelSignIn);
  const signInWithCode = useCloudStore((s) => s.signInWithCode);
  const signOut = useCloudStore((s) => s.signOut);
  const setup = useCloudStore((s) => s.setupEncryption);
  const rotate = useCloudStore((s) => s.rotateRecoveryKey);
  const confirm = useCloudStore((s) => s.confirmRecoveryKey);
  const clearError = useCloudStore((s) => s.clearError);

  const [showRecover, setShowRecover] = useState(false);
  const [justRecovered, setJustRecovered] = useState(false);
  const [typed, setTyped] = useState('');
  const [confirmSignOut, setConfirmSignOut] = useState(false);

  useEffect(() => {
    load();
  }, [load]);

  const pending = status.signedIn && status.device?.status === 'pending';
  const active = status.signedIn && status.device?.status === 'active';

  // While waiting for approval, check now and then (the other device may
  // approve at any moment). Slow on purpose: each check wakes the server.
  useEffect(() => {
    if (!pending) return;
    const t = setInterval(() => {
      refresh().then(() => {
        if (useCloudStore.getState().status.device?.status === 'active') loadDevices();
      });
    }, 10000);
    return () => clearInterval(t);
  }, [pending, refresh, loadDevices]);

  const errorBanner = error && (
    <div className="p-3 rounded-xl border border-destructive/40 bg-destructive/10 flex items-center justify-between gap-3 text-xs text-destructive">
      <span>{error}</span>
      <button onClick={clearError} className="underline text-[11px] cursor-pointer shrink-0">
        Dismiss
      </button>
    </div>
  );

  if (!status.available) {
    return (
      <Card>
        <Title icon={CloudOff}>VetroLog Cloud</Title>
        <Text>
          End-to-end encrypted sync of your connections and saved queries across devices, and secure sharing with your
          team. This build of VetroLog doesn't include it; it's available in the official releases.
        </Text>
      </Card>
    );
  }

  if (busy === 'load' && !status.signedIn) {
    return (
      <div className="flex items-center justify-center py-10 text-muted-foreground">
        <Loader2 className="size-4 animate-spin" />
      </div>
    );
  }

  // Signed out.
  if (!status.signedIn) {
    return (
      <div className="space-y-3">
        {errorBanner}
        <Card tone="primary">
          <Title icon={Cloud}>Sync across your devices</Title>
          <Text>
            Keep your connections, saved queries and workspace on every computer where you use VetroLog: desktop app and
            VS Code. Everything is <strong className="text-foreground">encrypted on this device</strong> before it's
            uploaded; VetroLog's servers can't read your hosts, users, passwords or queries.
          </Text>
          {status.codeSignIn ? (
            <div className="space-y-2.5">
              <Text>
                On any computer or phone, open{' '}
                <a
                  href={status.codeSignIn.verificationUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="text-primary underline"
                >
                  {status.codeSignIn.verificationUrl.replace(/^https:\/\//, '')}
                </a>
                , sign in to Google and enter this code:
              </Text>
              <div
                className="text-center font-mono text-xl tracking-[0.2em] font-semibold py-2 rounded-lg bg-background border border-border select-all"
                aria-label="Sign-in code"
              >
                {status.codeSignIn.userCode}
              </div>
              <div className="flex items-center justify-between gap-2">
                <span className="text-[11px] text-muted-foreground flex items-center gap-1.5">
                  <Loader2 className="size-3 animate-spin" />
                  Waiting for you to enter the code…
                </span>
                <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={cancelSignIn}>
                  Cancel
                </Button>
              </div>
            </div>
          ) : status.signingIn ? (
            <div className="flex items-center justify-between gap-2">
              <span className="text-[11px] text-muted-foreground flex items-center gap-1.5">
                <Loader2 className="size-3 animate-spin" />
                Finish signing in with Google in your browser…
              </span>
              <div className="flex gap-1.5">
                <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={cancelSignIn}>
                  Cancel
                </Button>
                <Button type="button" variant="outline" size="sm" className="h-7 text-xs" onClick={signIn}>
                  Open again
                </Button>
              </div>
            </div>
          ) : (
            <Button type="button" onClick={signIn} disabled={busy === 'signIn'} className="w-full h-9 text-xs gap-2">
              {busy === 'signIn' ? <Loader2 className="size-3.5 animate-spin" /> : <Cloud className="size-3.5" />}
              <span>Turn on Cloud Sync with Google</span>
            </Button>
          )}
          {!status.signingIn && (
            <button
              type="button"
              onClick={signInWithCode}
              disabled={busy === 'codeSignIn'}
              className="text-[11px] text-primary underline cursor-pointer disabled:opacity-60"
            >
              {busy === 'codeSignIn' ? 'Getting a code…' : 'On a remote machine or no browser here? Sign in with a code'}
            </button>
          )}
        </Card>
      </div>
    );
  }

  const signOutCard = (
    <div className="pt-1 flex items-center justify-between gap-2 border-t border-border/60">
      <span className="text-[10px] text-muted-foreground truncate">
        Signed in as {status.user?.email}
        {status.offline && ' · offline'}
      </span>
      {confirmSignOut ? (
        <div className="flex items-center gap-1.5 shrink-0">
          <span className="text-[10px] text-muted-foreground">Remove this device from your account?</span>
          <Button type="button" variant="ghost" size="sm" className="h-7 text-xs" onClick={() => setConfirmSignOut(false)}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="destructive"
            size="sm"
            className="h-7 text-xs gap-1.5"
            disabled={busy === 'signOut'}
            onClick={async () => {
              await signOut();
              setConfirmSignOut(false);
            }}
          >
            {busy === 'signOut' && <Loader2 className="size-3 animate-spin" />}
            Sign out
          </Button>
        </div>
      ) : (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="h-7 text-xs gap-1.5 text-muted-foreground shrink-0"
          onClick={() => setConfirmSignOut(true)}
        >
          <LogOut className="size-3" />
          <span>Sign out of Cloud</span>
        </Button>
      )}
    </div>
  );

  // Waiting for approval from another device, or for the recovery key.
  if (pending) {
    return (
      <div className="space-y-3">
        {errorBanner}
        <Card tone="primary">
          <Title icon={Smartphone}>Approve this device</Title>
          <Text>
            Open VetroLog on a device that's already signed in, go to <strong className="text-foreground">Profile → Cloud
            Sync</strong>, and approve <strong className="text-foreground">{status.device?.name}</strong>. Check that it
            shows this security code:
          </Text>
          {status.device?.fingerprint && <SecurityCode code={status.device.fingerprint} />}
          <div className="flex items-center justify-between">
            <span className="text-[10px] text-muted-foreground flex items-center gap-1.5">
              <Loader2 className="size-3 animate-spin" />
              Waiting for approval…
            </span>
            <Button type="button" variant="ghost" size="sm" className="h-7 text-xs gap-1.5" onClick={refresh}>
              <RefreshCw className="size-3" />
              <span>Check now</span>
            </Button>
          </div>
        </Card>
        {showRecover ? (
          <RecoverForm
            onDone={() => {
              setShowRecover(false);
              setJustRecovered(true);
            }}
          />
        ) : (
          <button
            type="button"
            onClick={() => setShowRecover(true)}
            className="text-[11px] text-primary underline cursor-pointer"
          >
            No other device? Use your recovery key
          </button>
        )}
        {signOutCard}
      </div>
    );
  }

  if (!active) return null;

  // A new recovery key to save (after setup or rotation).
  if (recoveryKey) {
    return (
      <div className="space-y-3">
        {errorBanner}
        <RecoveryKeyPanel recoveryKey={recoveryKey} />
      </div>
    );
  }

  // First device: set up encryption.
  if (!status.setupDone) {
    return (
      <div className="space-y-3">
        {errorBanner}
        <Card tone="primary">
          <Title icon={Lock}>Set up end-to-end encryption</Title>
          <Text>
            VetroLog creates keys on this device to encrypt your data, plus a <strong className="text-foreground">recovery
            key</strong> for you to keep. Your other devices get the keys when you approve them from here.
          </Text>
          <Button type="button" onClick={setup} disabled={busy === 'setup'} className="w-full h-9 text-xs gap-2">
            {busy === 'setup' ? <Loader2 className="size-3.5 animate-spin" /> : <ShieldCheck className="size-3.5" />}
            <span>Set up encryption</span>
          </Button>
        </Card>
        {signOutCard}
      </div>
    );
  }

  // The device has no keys (e.g. they were refused as unverifiable).
  if (!status.unlocked) {
    return (
      <div className="space-y-3">
        {errorBanner}
        <Card>
          <Title icon={KeyRound}>This device needs your keys</Title>
          <Text>Approve it again from another device, or unlock it with your recovery key.</Text>
          <RecoverForm onDone={() => setJustRecovered(true)} />
        </Card>
        {signOutCard}
      </div>
    );
  }

  return (
    <div className="space-y-3">
      {errorBanner}
      {justRecovered && (
        <Card tone="primary">
          <Title icon={KeyRound}>Make a new recovery key</Title>
          <Text>You just used your recovery key. Replace it with a new one and save that instead.</Text>
          <Button
            type="button"
            onClick={async () => {
              await rotate();
              if (useCloudStore.getState().recoveryKey) setJustRecovered(false);
            }}
            disabled={busy === 'rotate'}
            className="h-8 text-xs gap-2"
          >
            {busy === 'rotate' && <Loader2 className="size-3.5 animate-spin" />}
            <span>Create new recovery key</span>
          </Button>
        </Card>
      )}
      {!status.recoveryConfirmed && !justRecovered && (
        <Card tone="primary">
          <Title icon={KeyRound}>Confirm your recovery key</Title>
          <ConfirmRecoveryForm
            typed={typed}
            setTyped={setTyped}
            busy={busy === 'confirm'}
            onSubmit={() => confirm(typed)}
            hint="Enter the recovery key from your Emergency Kit to confirm you saved it."
          />
          <button type="button" onClick={rotate} className="text-[11px] text-primary underline cursor-pointer">
            Lost it? Create a new one
          </button>
        </Card>
      )}

      <Card tone="ok">
        <div className="flex items-center justify-between">
          <Title icon={ShieldCheck}>End-to-end encryption is on</Title>
          <Button type="button" variant="ghost" size="sm" className="h-7 text-xs gap-1.5" onClick={() => load()} disabled={busy === 'load'}>
            <RefreshCw className={`size-3 ${busy === 'load' ? 'animate-spin' : ''}`} />
          </Button>
        </div>
        <Text>
          Your connections (with their passwords), saved queries and theme sync between your approved devices. Only they
          hold the keys. Local SQLite files, SSH key and certificate paths, and AI settings stay on each device.
        </Text>
        {status.recoveryConfirmed ? (
          <>
            <SyncStatusCard />
            <ConflictsList />
            <RestorePoint />
          </>
        ) : (
          <Text>Sync starts once you confirm your recovery key above.</Text>
        )}
        {status.rotationPending && (
          <Text>A removed device may still hold your keys; they're replaced on the next sync.</Text>
        )}
      </Card>

      <DevicesList />

      <div className="flex items-center justify-between text-[11px]">
        <span className="text-muted-foreground">Recovery key</span>
        <Button type="button" variant="outline" size="sm" className="h-7 text-xs gap-1.5" onClick={rotate} disabled={busy === 'rotate'}>
          {busy === 'rotate' ? <Loader2 className="size-3 animate-spin" /> : <KeyRound className="size-3" />}
          <span>Replace recovery key</span>
        </Button>
      </div>
      <AccountData />
      {signOutCard}
    </div>
  );
}
