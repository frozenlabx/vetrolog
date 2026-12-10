-- VetroLog Cloud, Release A: accounts, devices, end-to-end encrypted vaults.
--
-- The server never sees plaintext user data: connection details, queries and
-- settings arrive as ciphertext, and vault keys only as copies wrapped to a
-- device, a user or the recovery key. Ids are UUIDv7 made by the API.

CREATE SCHEMA IF NOT EXISTS app;

CREATE TABLE app.users (
    id          uuid PRIMARY KEY,
    google_sub  text NOT NULL UNIQUE,
    email       text NOT NULL,              -- lower-cased
    name        text NOT NULL DEFAULT '',
    picture     text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended', 'deleted')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    deleted_at  timestamptz
);

-- A signed-in app install. Its keys are made on the device; private halves
-- never leave it.
CREATE TABLE app.devices (
    id            uuid PRIMARY KEY,
    user_id       uuid NOT NULL REFERENCES app.users(id) ON DELETE CASCADE,
    name          text NOT NULL,
    platform      text NOT NULL,              -- darwin, windows, linux
    surface       text NOT NULL,              -- desktop, vscode
    enc_pubkey    bytea NOT NULL,             -- HPKE (ML-KEM-768 + X25519)
    sign_pubkey   bytea NOT NULL,             -- Ed25519
    fingerprint   text NOT NULL,
    status        text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'active', 'revoked')),
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    revoked_at    timestamptz
);
CREATE INDEX devices_by_user ON app.devices(user_id);

-- A new device asks an existing one to approve it (compare fingerprints).
CREATE TABLE app.device_approval_requests (
    id          uuid PRIMARY KEY,
    user_id     uuid NOT NULL REFERENCES app.users(id) ON DELETE CASCADE,
    device_id   uuid NOT NULL REFERENCES app.devices(id) ON DELETE CASCADE,
    status      text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'denied', 'expired')),
    decided_by  uuid REFERENCES app.devices(id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    decided_at  timestamptz
);
CREATE INDEX approval_requests_by_user ON app.device_approval_requests(user_id, status);

-- One-time nonces bound into Google ID tokens (replay protection).
CREATE TABLE app.auth_nonces (
    id          uuid PRIMARY KEY,
    nonce_hash  bytea NOT NULL UNIQUE,
    expires_at  timestamptz NOT NULL,
    used_at     timestamptz
);

-- Refresh tokens: stored only as keyed hashes, rotated on every use; reusing
-- an old one revokes its whole family.
CREATE TABLE app.refresh_tokens (
    id                 uuid PRIMARY KEY,
    family_id          uuid NOT NULL,
    user_id            uuid NOT NULL REFERENCES app.users(id) ON DELETE CASCADE,
    device_id          uuid NOT NULL REFERENCES app.devices(id) ON DELETE CASCADE,
    token_hash         bytea NOT NULL UNIQUE,
    parent_id          uuid,
    created_at         timestamptz NOT NULL DEFAULT now(),
    expires_at         timestamptz NOT NULL,   -- sliding (30 days)
    family_expires_at  timestamptz NOT NULL,   -- absolute (180 days)
    used_at            timestamptz,
    revoked_at         timestamptz
);
CREATE INDEX refresh_tokens_by_family ON app.refresh_tokens(family_id);
CREATE INDEX refresh_tokens_by_device ON app.refresh_tokens(device_id);

-- The account's own key pairs (public halves; private halves only wrapped).
CREATE TABLE app.user_keys (
    user_id               uuid PRIMARY KEY REFERENCES app.users(id) ON DELETE CASCADE,
    enc_pubkey            bytea NOT NULL,
    sign_pubkey           bytea NOT NULL,
    created_at            timestamptz NOT NULL DEFAULT now()
);

-- Public halves of the keys derived from the user's recovery key.
CREATE TABLE app.recovery (
    user_id      uuid PRIMARY KEY REFERENCES app.users(id) ON DELETE CASCADE,
    kem_pubkey   bytea NOT NULL,   -- vault keys are also wrapped to this
    auth_pubkey  bytea NOT NULL,   -- proves knowledge of the recovery key
    confirmed_at timestamptz,      -- user re-typed it: sync may start
    created_at   timestamptz NOT NULL DEFAULT now(),
    rotated_at   timestamptz
);

CREATE TABLE app.vaults (
    id                   uuid PRIMARY KEY,
    kind                 text NOT NULL CHECK (kind IN ('personal', 'org')),
    owner_user_id        uuid REFERENCES app.users(id) ON DELETE CASCADE,
    seq                  bigint NOT NULL DEFAULT 0,     -- last change number
    current_key_version  integer NOT NULL DEFAULT 1,
    rotating             boolean NOT NULL DEFAULT false,
    created_at           timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX one_personal_vault ON app.vaults(owner_user_id) WHERE kind = 'personal';

-- A vault key (version) wrapped to one device, user or recovery key, signed
-- by the device that wrapped it.
CREATE TABLE app.vault_key_grants (
    vault_id      uuid NOT NULL REFERENCES app.vaults(id) ON DELETE CASCADE,
    key_version   integer NOT NULL,
    grantee_type  text NOT NULL CHECK (grantee_type IN ('device', 'user', 'recovery')),
    grantee_id    uuid NOT NULL,
    wrapped_key   bytea NOT NULL,
    granted_by    uuid REFERENCES app.devices(id) ON DELETE SET NULL,
    signature     bytea NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (vault_id, key_version, grantee_type, grantee_id)
);
CREATE INDEX grants_by_grantee ON app.vault_key_grants(grantee_type, grantee_id);

-- After a rotation, each old key version wrapped under the new one, so
-- history stays readable.
CREATE TABLE app.vault_key_chain (
    vault_id      uuid NOT NULL REFERENCES app.vaults(id) ON DELETE CASCADE,
    key_version   integer NOT NULL,   -- the old version
    wrapped_key   bytea NOT NULL,     -- under key_version + 1
    PRIMARY KEY (vault_id, key_version)
);

-- Encrypted items. rev is the vault seq of the last change (gap-free cursor).
CREATE TABLE app.items (
    vault_id     uuid NOT NULL REFERENCES app.vaults(id) ON DELETE CASCADE,
    id           uuid NOT NULL,
    item_type    text NOT NULL,
    rev          bigint NOT NULL,
    key_version  integer NOT NULL,
    ciphertext   bytea,               -- NULL once deleted
    deleted      boolean NOT NULL DEFAULT false,
    size         integer NOT NULL DEFAULT 0,
    updated_by   uuid REFERENCES app.devices(id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (vault_id, id)
);
CREATE INDEX items_changes ON app.items(vault_id, rev);

CREATE TABLE app.item_versions (
    vault_id     uuid NOT NULL,
    item_id      uuid NOT NULL,
    rev          bigint NOT NULL,
    key_version  integer NOT NULL,
    ciphertext   bytea,
    deleted      boolean NOT NULL,
    updated_by   uuid,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (vault_id, item_id, rev),
    FOREIGN KEY (vault_id, item_id) REFERENCES app.items(vault_id, id) ON DELETE CASCADE
);

-- Replays of a write with the same Idempotency-Key get the first answer.
CREATE TABLE app.idempotency_keys (
    user_id     uuid NOT NULL REFERENCES app.users(id) ON DELETE CASCADE,
    key         text NOT NULL,
    status      integer NOT NULL,
    response    jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, key)
);

-- Append-only audit log, hash-chained so tampering is detectable.
CREATE TABLE app.audit_events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at         timestamptz NOT NULL DEFAULT now(),
    user_id    uuid,
    device_id  uuid,
    action     text NOT NULL,
    target     text NOT NULL DEFAULT '',
    prev_hash  bytea NOT NULL,
    hash       bytea NOT NULL
);
CREATE INDEX audit_by_user ON app.audit_events(user_id, id);

-- Least privilege: the API's own login (vetrolog_app) may read and write
-- rows but not change the schema, and may only add to the audit log.
-- Skipped where the role does not exist (local development).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'vetrolog_app') THEN
        GRANT USAGE ON SCHEMA app TO vetrolog_app;
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA app TO vetrolog_app;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA app TO vetrolog_app;
        REVOKE UPDATE, DELETE, TRUNCATE ON app.audit_events FROM vetrolog_app;
        -- Tables added by later migrations get the same row access.
        ALTER DEFAULT PRIVILEGES IN SCHEMA app GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO vetrolog_app;
        ALTER DEFAULT PRIVILEGES IN SCHEMA app GRANT USAGE, SELECT ON SEQUENCES TO vetrolog_app;
    END IF;
END
$$;
