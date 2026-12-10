-- One-time challenges a device signs with the recovery key's auth key to
-- prove the user has it.
CREATE TABLE app.recovery_challenges (
    id              uuid PRIMARY KEY,
    user_id         uuid NOT NULL REFERENCES app.users(id) ON DELETE CASCADE,
    device_id       uuid NOT NULL REFERENCES app.devices(id) ON DELETE CASCADE,
    challenge       bytea NOT NULL,
    expires_at      timestamptz NOT NULL,
    used_at         timestamptz
);
CREATE INDEX recovery_challenges_by_user ON app.recovery_challenges(user_id);
