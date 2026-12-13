# How VetroLog Cloud Sync works

VetroLog Cloud keeps your saved connections, saved queries and theme the same
on every computer you use. It also lets you pick up the editor tabs you had
open on another device. Everything is **encrypted on your device before it
leaves**. The server stores only ciphertext and cannot read your data.

Sync is optional. VetroLog works fully offline, and if the cloud is
unreachable you lose nothing: changes wait on the device and upload later.

This page explains how sync works, for users who want to know what happens
to their data and for contributors changing the code. The cryptography
(keys, envelopes, device approval, recovery) is covered in depth in
[cloud-security.md](cloud-security.md). Running and deploying the server is
covered in [cloud/README.md](../cloud/README.md).

## What syncs and what stays on the device

| Syncs | Stays on this device |
|---|---|
| Saved connections, including passwords and SSH passphrases | SQLite connections (they point at a file on one computer) |
| Saved queries | File paths inside a connection: SSL certificate and key files, SSH key files |
| Theme and appearance | AI settings (they hold API keys) |
| Your open editor tabs, shown on other devices as "Continue from …" | Query results and connection state |

Pasted key material, such as a PEM key typed into a connection, does sync.
Only *file paths* stay local.

## The big picture

```
 Device A (desktop app)                           Device B (VS Code / web mode)
 ┌──────────────────────────┐                     ┌──────────────────────────┐
 │ local SQLite database    │                     │ local SQLite database    │
 │  records + "dirty" flag  │                     │                          │
 │ sync engine              │   HTTPS, only       │ sync engine              │
 │  encrypt ⇄ decrypt       │ ◄── ciphertext ───► │  encrypt ⇄ decrypt       │
 └──────────────────────────┘                     └──────────────────────────┘
                     ▲                                   ▲
                     └──────────►  VetroLog Cloud API  ◄─┘
                                   (Go, Fly.io)
                                        │ ciphertext, ids, revisions
                                        ▼
                                   Postgres (Neon)
```

- Each device keeps its own full copy of your data in its local database.
  Editing never waits for the network.
- The server is a relay and a backup. It orders changes and keeps history.
  It never sees names, hosts, users, passwords or SQL.

## Before a device can sync

A device syncs only when all of these are true. The Cloud Sync panel in
Profile shows which step is missing.

1. **Signed in with Google.** The first device of an account is trusted
   straight away.
2. **Encryption is set up** (first device only). The app creates your vault
   key and a **recovery key**, which you must save and confirm by retyping
   part of it. Sync stays off until you do, because losing every device
   *and* the recovery key means the data cannot be decrypted. Nobody,
   including us, can recover it.
3. **Approved** (every later device). A new device waits until an existing
   one approves it. You compare the security codes shown on both screens.
   The approving device then hands over the vault key, encrypted for the
   new device only.

## One sync run

Every run does the same three things, in this order.

### 1. Pull
- The device asks the server "what changed since sequence number N?". N is
  the last position this device has seen.
- The server hands out changes in order, up to 200 at a time. Every write
  to your vault gets the next number with no gaps, so a device can never
  skip a change.
- For each item, the device:
  1. **Decrypts and checks it.**
     - The ciphertext is bound to the vault, the item id and the item type,
       so the server cannot move one record's content onto another.
     - Each item carries a **hybrid logical clock** timestamp.
     - The device refuses a version older than one it already has, which
       would be the server replaying old data, and refuses one more than
       24 hours in the future.
  2. **Applies it**, depending on what is on this device:

     | On this device | What happens |
     |---|---|
     | Nothing, or unchanged since the last sync | The remote version is written, keeping this device's file paths |
     | Deleted here, edited there | The edit wins and the record comes back (nothing is lost) |
     | Edited here, deleted there | The local edit is kept and uploaded again |
     | Edited on both | Merged; see [Conflicts](#conflicts) |
- Remote changes are written with **compare-and-set**: if you edit the
  record while the sync is running, your edit is kept and merged on the
  next run instead of being overwritten.

### 2. Push
- Every record you changed locally is marked **dirty**.
- The device encrypts each dirty record and uploads them in batches. A
  batch holds up to 100 writes or 640 KiB of ciphertext.
- Each write says which revision it was based on (`base_rev`):
  - If the server still has that revision, the write is applied and gets a
    new one.
  - If another device wrote first, the server answers **conflict** and
    sends the current version. The device merges and pushes again, up to 3
    rounds per run.
- Each batch has an **idempotency key**. If the connection drops after the
  server saved it, the retry returns the first answer instead of applying
  the batch twice.

### 3. Done
The status panel updates (last sync time, changes received, conflicts to
review). Open lists such as connections and saved queries reload
automatically when changes arrived.

## When sync runs

| Trigger | When |
|---|---|
| App start | After about 2 seconds |
| You change something | 1.5 seconds after the last edit, so a burst of edits becomes one sync |
| Background | Every 60 seconds |
| "Sync now" button | Immediately |
| Server unreachable | Retries back off: 1, 2, 4… up to 15 minutes |

- **Open tabs:** they upload at most every 5 minutes on the background
  schedule, or straight away with "Sync now", because they change
  constantly while you type.
- **Two VetroLog windows on one computer:** if the desktop app and VS Code
  run together, only one of them syncs at a time. They hold a short lease
  in the local database, and both share the same local data.

## Conflicts

A conflict happens when two devices change the same record before either
has synced. The device that finds it merges **field by field** against the
last version both sides agreed on (the *base*):

- **A field changed on one side only:** that change is kept. So if you
  rename a connection on one laptop and change its port on the other, both
  changes survive.
- **The same field changed differently on both sides:** the newer change
  wins.
- **Exception, a saved query's SQL edited on both sides:** both versions
  are kept.
  - Your version is saved as a copy named "… (conflict copy)".
  - It is listed under Conflicts in the Cloud Sync panel.
  - Delete or rename the copy once you've compared them, and it drops off
    the list.
- **Settings** (theme): the newer value wins.

## Paths that belong to one computer

A connection may use files on disk: an SSL certificate, an SSH key, or a
SQLite file. Those paths are meaningless on another computer. Once a device
has its own value for one of these fields, incoming versions from other
devices never replace it. Everything else about the connection still syncs.

## Continue from another device

- Each device uploads its open tabs as a separate item:
  - up to 30 tabs and 48 KiB in total
  - a tab whose query is over 16 KiB is skipped
- Other devices **do not merge** these into their own tabs. They store them
  separately and offer **Continue from "MacBook (VS Code)"** in the tab
  strip, which opens copies of those tabs.
- A removed device's tabs disappear from the list.

## History and restore

- The server keeps earlier versions of every synced record. The free public
  server keeps the newest 10 versions, plus any from the last 14 days.
- **Restore one record:** use the history button on a connection or saved
  query, then pick a version.
- **Restore a point in time:** "Restore point" in the Cloud Sync panel brings
  back everything as it was at a moment you choose:
  - records changed or deleted since then are restored
  - records created since then are kept
- A restore is written as a **new version** that syncs like any edit, so a
  restore can itself be undone.
- File paths on this device stay as they are.
- Deleted records are kept on the server for 90 days, then purged.
  - A device offline for longer than that downloads everything again when
    it returns (a full resync).
  - Local records whose server copy was purged meanwhile are then removed.

## Removing a device

Removing a device (for example a lost laptop) does more than sign it out:

1. The server revokes the device and its sessions.
2. On the next sync, a remaining device creates a **new vault key**. It
   encrypts that key for every other remaining device and the recovery key,
   but not for the removed one.
3. Every item is re-encrypted under the new key. If this is interrupted,
   whichever device syncs next finishes it. While it runs, the server
   refuses writes made with the old key, so nothing is left behind under it.

From then on the removed device cannot read anything new. Anything it had
already downloaded stays on that machine. If it held database passwords,
change those passwords at the database itself.

## On the server

- **Ordering:** each write takes a lock on your vault's row and gets the next
  sequence number. This is what makes "changes since N" gap-free.
- **Quotas** on the free public server: 1,000 items, 64 KiB per item and
  10 MiB per account. `GET /v1/meta` reports the limits. A self-hosted
  server can raise them.
- **Keeping the database asleep:** the free database plan is billed by
  active time, so:
  - "Anything new?" checks with nothing new are answered from the server's
    memory.
  - Sessions and device checks last an hour.
  - An open but idle app wakes the database about once an hour.
- **Cleanup:** once a day per vault, during normal traffic (no timers), the
  server purges deleted items older than 90 days and drops idempotency keys
  older than a day.

## When things go wrong

| Situation | What you see | What happens to your data |
|---|---|---|
| No internet, or the server is down | "VetroLog Cloud can't be reached right now…" | Nothing is lost. Edits stay marked dirty and upload when it's back |
| Account quota full | An error in the Cloud Sync panel | Local edits are kept; sync resumes once there's room |
| Item written by a newer VetroLog | That item is skipped and logged | It arrives after you update: the first sync after updating downloads everything again |
| This device's database fails while applying a change (disk full, locked) | The sync shows an error | Nothing is skipped: the next sync fetches the same changes again |
| Tampered or replayed item from the server | The item is refused and logged | Your local copy is untouched |
| Another device's security code changed | Sync stops and names the device | Remove that device to continue |
| Offline longer than 90 days | A full download on reconnect | Local unsynced edits are kept |

## Code map

| Where | What |
|---|---|
| `internal/cloud/sync.go` | The engine: scheduling, pull, push, conflict handling, key rotation |
| `internal/cloud/merge.go` | Field-level three-way merge, and file paths kept per device |
| `internal/cloud/restore.go` | History, restore, point-in-time restore, other devices' tabs, conflict list |
| `internal/cloud/service.go` | Sign-in, device approval, keys and the status shown in the UI |
| `internal/cloud/crypto/` | Envelopes, key wrapping, signatures, hybrid logical clock |
| `internal/localstore/sync.go` | Local side: dirty flags, compare-and-set writes, per-item sync state |
| `internal/localstore/workspaces.go` | Open tabs: this device's own, and other devices' (stored encrypted) |
| `cloud/internal/items/` | Server: changes, batched writes, conflicts, quotas, history, snapshots, cleanup |
| `cloud/protocol/` | Wire types shared by app and server (no cryptography) |
| `frontend/src/features/cloud/` | Cloud Sync panel, status, history, conflicts, "Continue from …" |

## Testing

- `internal/cloud/sync_test.go` runs the real API in-process against
  Postgres with two and three devices. It covers:
  - sync in both directions
  - refusing rollback
  - key rotation after removing a device
  - no sync before the recovery key is confirmed
  - continue-from-device
  - history and restore
  - conflict copies
  - account export and deletion
- Server tests are in `cloud/internal/items/service_test.go`.
- CI runs all of these on every pull request that touches the cloud code.
- To try it by hand with two devices on one computer, see "Try sync with two
  devices on one machine" in [cloud/README.md](../cloud/README.md).
