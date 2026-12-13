# VetroLog Cloud API

The server behind VetroLog's optional cloud features: accounts, end-to-end
encrypted sync and backup of connections, saved queries and settings across
devices, and (later) teams.

**The server never sees your data.** Everything is encrypted on your devices
before upload; the server stores ciphertext plus the minimum needed to route it
(ids, sizes, timestamps). Keys exist only on your devices and, wrapped, under
your recovery key. VetroLog works fully without the cloud; sync is opt-in.

How sync works, step by step: [docs/cloud-sync.md](../docs/cloud-sync.md).
Security design: [docs/cloud-security.md](../docs/cloud-security.md).

Status: Release A is complete: accounts, device approval, recovery key,
end-to-end encrypted sync, version history and restore, account export and
deletion. The public instance runs at `https://vetrolog-api.fly.dev`.
Teams come next.

## Sign-in

1. `POST /v1/auth/nonce` → a one-time nonce.
2. The app signs in with Google (PKCE) passing that nonce, and gets an ID
   token.
3. `POST /v1/auth/google` with the ID token, the nonce id and the device's
   public keys → a session: a 1-hour access token (Ed25519 JWT) and a
   refresh token. The first device of an account is trusted; later ones
   wait for approval from an existing device.
4. `POST /v1/auth/refresh` spends the refresh token for a new pair. The
   request must be signed with the device's key (`X-Device-Signature`), so
   a stolen refresh token is useless elsewhere. Reusing a spent token signs
   that session out everywhere, except within 30 s (the app's other window
   racing), which returns `409 refresh_in_progress`.
5. `POST /v1/auth/logout`, `GET /v1/me`.

**Sign-in with a code** (VS Code Remote, machines without a browser), if
`GOOGLE_DEVICE_CLIENT_ID` and `_SECRET` are set: the app calls
`POST /v1/auth/device/start` and shows the code. The user enters it at
google.com/device on any browser. The app polls `POST /v1/auth/device/poll`
and the server polls Google. The ID token goes from Google straight to this
server; pending sign-ins live in memory, so polling never wakes the database.
`GET /v1/meta` reports `device_sign_in`.

Refresh tokens are stored only as HMACs under `REFRESH_TOKEN_PEPPER`.
Sign-ins, sign-outs and token theft are recorded in a hash-chained audit log.

## Layout

| Path | What |
|---|---|
| `cmd/vetrolog-api` | `serve` (default) and `migrate` commands |
| `internal/config` | settings from the environment |
| `internal/httpx` | middleware: request ids, logging, security headers, body limit, version gate, rate limit, RFC 9457 errors |
| `internal/auth` | Google sign-in (browser and with a code), tokens, sessions |
| `internal/account` | download your data, delete your account |
| `internal/keys` | encryption setup, recovery, devices, vault key rotation |
| `internal/items` | encrypted items: changes, batched writes, history, snapshots, quotas |
| `internal/server` | routes |
| `cloudtest` | the real API in-process, for the app's tests |
| `internal/store` | Postgres pool and migration runner |
| `migrations` | numbered SQL files, embedded in the binary |
| `protocol` | wire types shared with the app (no crypto) |
| `deploy/neon-roles.sql` | one-time database role setup, by hand |
| `deploy/neon-setup.sh` | the same, scripted: creates the roles and stores the connection strings in Fly |

## Run locally

```sh
# any Postgres 15+; e.g. Docker:
docker run -d --name vl-pg -e POSTGRES_PASSWORD=postgres -p 5432:5432 postgres:17
export DATABASE_URL=postgres://postgres:postgres@localhost:5432/postgres?sslmode=disable
go run ./cmd/vetrolog-api migrate
go run ./cmd/vetrolog-api serve       # http://localhost:8080/v1/meta
```

Tests (database tests are skipped without the variable):

```sh
VETROLOG_TEST_DATABASE_URL=$DATABASE_URL go test -race ./...
```

### Try sync with two devices on one machine

1. Run the API as above. Generate its sign-in keys with
   `go run ./cmd/vetrolog-api keygen`, which prints two lines to `export`.
   Also set `GOOGLE_CLIENT_IDS` to your Desktop (and Web) OAuth client ids.
   Keep these in `cloud/.env.local`, which git ignores, and load them with
   `set -a; . ./.env.local; set +a`.
2. In the repository root `.env`, set `VETROLOG_CLOUD_API_URL=http://127.0.0.1:8080`.
3. **Device A** is the desktop app: `wails dev` from the repository root.
4. **Device B** is the same app in web mode with its own home folder, so it
   has its own keys and data. Run it from the repository root so it reads `.env`:
   ```sh
   CGO_LDFLAGS="-framework UniformTypeIdentifiers -mmacosx-version-min=10.13" \
     go build -tags desktop,production -o /tmp/vetrolog-b .   # macOS needs the flag outside `wails build`
   mkdir -p /tmp/vl-home-b
   HOME=/tmp/vl-home-b /tmp/vetrolog-b --web --port 8788     # prints the URL to open
   ```
5. In each, open Profile → Cloud Sync and sign in with the same Google
   account:
   - On A, set up encryption and confirm the recovery key.
   - On B, sign in and wait for approval.
   - On A, approve B after comparing the fingerprints.
6. Things to try:
   - Changes to connections and saved queries reach the other device (press "Sync now" to skip the wait).
   - Editing the same saved query on both makes a conflict copy.
   - History restores an older version.
   - "Continue from…" shows the other device's tabs.
   - Removing B on A rotates the keys.

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `DATABASE_URL` | — | Pooled endpoint, role `vetrolog_app`. **Secret.** |
| `MIGRATE_DATABASE_URL` | `DATABASE_URL` | Direct endpoint, role `vetrolog_migrator`. **Secret.** |
| `ADDR` | `:8080` | |
| `MIN_CLIENT_VERSION` | `1.6.0` | Older apps get 426 and are asked to update |
| `SIGNUPS_OPEN` | `true` | `false`: existing users only |
| `CLIENT_IP_HEADER` | — | Trusted proxy header with the client IP (`Fly-Client-IP` on Fly) |
| `RATE_LIMIT_PER_MINUTE` | `120` | Per client IP |
| `AUTH_RATE_LIMIT_PER_MINUTE` | `30` | Per client IP, sign-in and token refresh endpoints |
| `CHANGE_CACHE` | on | Answer idle sync polls and device checks from memory so the database can sleep. Set `off` when running more than one API instance |
| `GOOGLE_CLIENT_IDS` | — | Comma-separated OAuth client ids whose ID tokens are accepted (the app's Desktop and Web clients) |
| `GOOGLE_DEVICE_CLIENT_ID` | — | OAuth client of type "TVs and Limited Input devices", for sign-in with a code. Optional |
| `GOOGLE_DEVICE_CLIENT_SECRET` | — | Its secret. **Secret** (unlike the Desktop client's, it stays on the server) |
| `TOKEN_SIGNING_KEY` | — | Ed25519 seed, base64. **Secret.** From `vetrolog-api keygen` |
| `TOKEN_SIGNING_KEY_PREV` | — | The previous key while rotating (tokens it signed stay valid) |
| `REFRESH_TOKEN_PEPPER` | — | ≥ 32 bytes, base64. **Secret.** From `vetrolog-api keygen` |

Without the sign-in settings the server still runs; sign-in endpoints answer
503.

Secrets live only in the environment (Fly secrets). Never put them in the
repository, the app, or logs.

## Production setup (one time)

Every secret below goes from one program straight into the next through a
pipe, or is typed into a hidden prompt. None of them is ever shown on screen,
pasted into chat or an issue, or committed. This repository is public.

1. **Fly.io** (Free plan):
   ```sh
   brew install flyctl && fly auth login
   cd cloud
   fly apps create vetrolog-api       # names are global: if taken, change `app` in fly.toml
   ```
2. **Neon** (free plan):
   - Copy the database owner's connection string from **Connect** in the Neon console. If it was ever shared, reset that role's password first.
   - Then run:
     ```sh
     deploy/neon-setup.sh vetrolog-api
     ```
   - It asks for the string (hidden as you paste) and creates the roles `vetrolog_migrator` and `vetrolog_app` with new random passwords.
   - It also stages `DATABASE_URL` (pooled host) and `MIGRATE_DATABASE_URL` (direct host) as Fly secrets.
   - To set up the roles by hand instead, use [`deploy/neon-roles.sql`](deploy/neon-roles.sql).
3. **The other secrets**, then the first deploy:
   ```sh
   fly secrets set --stage GOOGLE_CLIENT_IDS='<desktop client id>,<web client id>'
   go run ./cmd/vetrolog-api keygen | fly secrets import --stage   # signing key + pepper
   fly deploy --remote-only --ha=false   # --ha=false: one machine, not Fly's default two
   curl https://vetrolog-api.fly.dev/healthz                       # → ok
   ```
   - Client ids are not secret.
   - Sign-in with a code is optional. To enable it, also stage `GOOGLE_DEVICE_CLIENT_ID` and `GOOGLE_DEVICE_CLIENT_SECRET`, from a "TVs and Limited Input devices" client.
   - Migrations run first, as the `release_command`.
4. **GitHub**, so merges to `main` that touch `cloud/` deploy themselves (without the token, the deploy step is skipped), and release builds point at the server. Run from the repository root:
   ```sh
   fly tokens create deploy -a vetrolog-api | gh secret set FLY_API_TOKEN --env production
   gh secret set VETROLOG_GOOGLE_DESKTOP_CLIENT_ID       # each prompts for the value
   gh secret set VETROLOG_GOOGLE_DESKTOP_CLIENT_SECRET
   gh variable set VETROLOG_CLOUD_API_URL --body https://vetrolog-api.fly.dev
   ```
5. **Google**: on the OAuth consent screen, choose **Publish app**. Until then, only listed test users can sign in. Keep the old Web client's id in `GOOGLE_CLIENT_IDS` so older apps can still sign in.

## Staying inside the free tiers

The project has no budget, so the public instance is built to cost nothing:

- **One small Fly machine** (`shared-cpu-1x`, 256 MB) that stops when idle
  and starts on the next request. That is well inside the Fly Free plan's $5
  of monthly usage. Fly bills the card for anything over that, so don't add
  machines.
- **Neon sleeps when unused.** Its free plan counts compute hours, and the
  database only sleeps when nobody is connected, so: health checks never
  query it, the pool keeps no idle connections, and nothing polls it on a
  timer. "Anything new?" sync polls are answered from memory, and access
  tokens and device status last an hour, so an open but idle app wakes the
  database about once an hour, not every minute.
- **Quotas** per user on the public instance (see `GET /v1/meta`): 1,000
  items, 64 KiB per item, 10 MiB total, 10 versions / 14 days of history,
  teams of up to 5. `SIGNUPS_OPEN=false` pauses new sign-ups if the instance
  nears its limits.
- **Local-first**: if the cloud is down or out of quota, the app keeps
  working and sync resumes later. Nothing is lost.

## Self-hosting

Any team can run its own server with its own Postgres and raise the limits:

```sh
docker build -t vetrolog-api .
docker run --rm -e DATABASE_URL=… vetrolog-api /vetrolog-api migrate
docker run -d -p 8080:8080 -e DATABASE_URL=… vetrolog-api
```
