# VetroLog Cloud API

The server behind VetroLog's optional cloud features: accounts, end-to-end
encrypted sync and backup of connections, saved queries and settings across
devices, and (later) teams.

**The server never sees your data.** Everything is encrypted on your devices
before upload; the server stores ciphertext plus the minimum needed to route it
(ids, sizes, timestamps). Keys exist only on your devices and, wrapped, under
your recovery key. VetroLog works fully without the cloud; sync is opt-in.

Status: skeleton (health, metadata, database schema). Sign-in, devices and
sync land in follow-up changes.

## Layout

| Path | What |
|---|---|
| `cmd/vetrolog-api` | `serve` (default) and `migrate` commands |
| `internal/config` | settings from the environment |
| `internal/httpx` | middleware: request ids, logging, security headers, body limit, version gate, rate limit, RFC 9457 errors |
| `internal/server` | routes |
| `internal/store` | Postgres pool and migration runner |
| `migrations` | numbered SQL files, embedded in the binary |
| `protocol` | wire types shared with the app (no crypto) |
| `deploy/neon-roles.sql` | one-time database role setup |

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

Secrets live only in the environment (Fly secrets). Never put them in the
repository, the app, or logs.

## Production setup (one time)

1. **Neon** (free plan): in the SQL editor, as the database owner, run
   [`deploy/neon-roles.sql`](deploy/neon-roles.sql) with two new long random
   passwords. Build two connection strings: the **direct** host as
   `vetrolog_migrator`, the **pooled** (`-pooler`) host as `vetrolog_app`.
2. **Fly.io** (free plan), from `cloud/`:
   ```sh
   fly apps create vetrolog-api
   fly secrets set DATABASE_URL='postgres://vetrolog_app:…@…-pooler…/neondb?sslmode=require' \
                   MIGRATE_DATABASE_URL='postgres://vetrolog_migrator:…@…/neondb?sslmode=require'
   fly deploy
   ```
3. **GitHub**: add the `FLY_API_TOKEN` secret (`fly tokens create deploy`)
   to the `production` environment. Merges to `main` that touch `cloud/`
   then deploy automatically; without the secret the deploy step is skipped.

## Staying inside the free tiers

The project has no budget, so the public instance is built to cost nothing:

- **One small Fly machine** (`shared-cpu-1x`, 256 MB) that stops when idle
  and starts on the next request.
- **Neon sleeps when unused.** Its free plan counts compute hours, and the
  database only sleeps when nobody is connected, so: health checks never
  query it, the pool keeps no idle connections, and nothing polls it on a
  timer. (Later: "anything new?" sync polls are answered from memory.)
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
