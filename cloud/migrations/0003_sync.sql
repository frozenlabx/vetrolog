-- Sync bookkeeping.
--   purged_seq: tombstones of changes up to this seq may have been purged;
--               a client whose cursor is older must resync from scratch.
--   maintained_at: last daily cleanup (done during a write, never by a timer,
--               so an idle vault never wakes the database).
ALTER TABLE app.vaults ADD COLUMN purged_seq bigint NOT NULL DEFAULT 0;
ALTER TABLE app.vaults ADD COLUMN maintained_at timestamptz NOT NULL DEFAULT now();

-- Snapshot queries ("each item as of time T") and history cleanup.
CREATE INDEX item_versions_by_time ON app.item_versions(vault_id, created_at);

-- Old idempotency keys are dropped after a day.
CREATE INDEX idempotency_keys_by_time ON app.idempotency_keys(created_at);
