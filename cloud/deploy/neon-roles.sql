-- One-time setup of the Neon database for VetroLog Cloud.
--
-- Run as the database owner (e.g. neondb_owner) in the Neon SQL editor,
-- after replacing both passwords with long random ones. Never commit the
-- real passwords; put the connection strings in Fly secrets only:
--   MIGRATE_DATABASE_URL: direct endpoint (no "-pooler"), user vetrolog_migrator
--   DATABASE_URL:         pooled endpoint ("-pooler"),     user vetrolog_app
--
-- The migrator creates and owns the schema; the migrations grant the app
-- role row access only (no schema changes, append-only audit log).

CREATE ROLE vetrolog_migrator LOGIN PASSWORD 'REPLACE_WITH_A_LONG_RANDOM_PASSWORD';
CREATE ROLE vetrolog_app      LOGIN PASSWORD 'REPLACE_WITH_ANOTHER_LONG_RANDOM_PASSWORD';

GRANT CREATE ON DATABASE neondb TO vetrolog_migrator;     -- CREATE SCHEMA app
GRANT USAGE, CREATE ON SCHEMA public TO vetrolog_migrator; -- schema_migrations
