#!/bin/bash
# One-time Neon setup for a VetroLog Cloud server on Fly.io.
#
#   cloud/deploy/neon-setup.sh [fly-app-name]      (default: vetrolog-api)
#
# 1. Asks for your Neon owner connection string (hidden input).
# 2. Creates the roles vetrolog_migrator and vetrolog_app with new random
#    passwords (same grants as neon-roles.sql). Running it again resets them.
# 3. Stages DATABASE_URL (pooled, vetrolog_app) and MIGRATE_DATABASE_URL
#    (direct, vetrolog_migrator) as secrets of the Fly app.
#
# Nothing secret is printed or written to disk. Needs psql, fly, openssl and
# python3, and `fly auth login` first.
set -euo pipefail
APP="${1:-vetrolog-api}"

for tool in psql fly openssl python3; do
  command -v "$tool" >/dev/null || { echo "Missing $tool. Install it and run again."; exit 1; }
done

echo "Paste the Neon connection string for the database owner (e.g. neondb_owner),"
echo "then press Enter. Nothing will show while you paste. That is normal."
read -rs OWNER_URL; echo
OWNER_URL="$(printf '%s' "$OWNER_URL" | tr -d '[:space:]')"
[ -n "$OWNER_URL" ] || { echo "Nothing was pasted. Run the script again."; exit 1; }

eval "$(python3 - "$OWNER_URL" <<'PY'
import sys, shlex, urllib.parse as u
p = u.urlsplit(sys.argv[1])
host = p.hostname or ""
if p.scheme not in ("postgres", "postgresql") or not host.endswith(".neon.tech"):
    print('echo "That does not look like a Neon connection string (postgresql://...neon.tech/...)."; exit 1')
    sys.exit()
first, rest = host.split(".", 1)
first = first.removesuffix("-pooler")
print("DIRECT_HOST=" + shlex.quote(f"{first}.{rest}"))
print("POOLED_HOST=" + shlex.quote(f"{first}-pooler.{rest}"))
print("DB=" + shlex.quote(p.path.lstrip("/") or "neondb"))
PY
)"

echo "Connecting to Neon (database: $DB)..."
psql "$OWNER_URL" -X -q -c 'select 1' >/dev/null || {
  echo "Could not connect. Check that you copied the whole string, including the password."; exit 1; }

# Hex passwords need no escaping in SQL or URLs.
MIG_PW="$(openssl rand -hex 32)"
APP_PW="$(openssl rand -hex 32)"

echo "Creating the database roles..."
psql "$OWNER_URL" -X -q -v ON_ERROR_STOP=1 >/dev/null <<SQL
DO \$\$ BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vetrolog_migrator') THEN
    ALTER ROLE vetrolog_migrator LOGIN PASSWORD '$MIG_PW';
  ELSE
    CREATE ROLE vetrolog_migrator LOGIN PASSWORD '$MIG_PW';
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vetrolog_app') THEN
    ALTER ROLE vetrolog_app LOGIN PASSWORD '$APP_PW';
  ELSE
    CREATE ROLE vetrolog_app LOGIN PASSWORD '$APP_PW';
  END IF;
END \$\$;
GRANT CREATE ON DATABASE "$DB" TO vetrolog_migrator;
GRANT USAGE, CREATE ON SCHEMA public TO vetrolog_migrator;
SQL

MIGRATE_URL="postgres://vetrolog_migrator:$MIG_PW@$DIRECT_HOST/$DB?sslmode=require"
APP_URL="postgres://vetrolog_app:$APP_PW@$POOLED_HOST/$DB?sslmode=require"

echo "Checking the new roles can log in..."
for _ in 1 2 3 4 5; do
  if psql "$MIGRATE_URL" -X -q -c 'select 1' >/dev/null 2>&1 &&
     psql "$APP_URL" -X -q -c 'select 1' >/dev/null 2>&1; then ok=1; break; fi
  sleep 3
done
[ "${ok:-}" = 1 ] || { echo "The new roles could not log in yet. Wait a minute and run the script again."; exit 1; }

echo "Saving the connection strings as secrets of Fly app $APP..."
printf 'DATABASE_URL=%s\nMIGRATE_DATABASE_URL=%s\n' "$APP_URL" "$MIGRATE_URL" |
  fly secrets import --stage -a "$APP" >/dev/null

unset OWNER_URL MIG_PW APP_PW MIGRATE_URL APP_URL
echo
echo "Done. They take effect on the next deploy (fly deploy)."
