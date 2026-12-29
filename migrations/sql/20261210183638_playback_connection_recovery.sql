-- +goose Up
-- Escalating learned-limit TTLs and strike history for playback connection recovery.
-- limit_kbps and observed_at stay paired (both NULL when cleared) so older replicas
-- running during a rolling deploy never scan a NULL limit_kbps.
-- limit_expiry_observed_at pairs limit_expires_at with the exact observed_at
-- timestamp that wrote it so an older replica updating observed_at without
-- touching limit_expires_at cannot inherit an earlier observation's future expiry.
-- sample_cleared_at is when a manual speed test last cleared the playback sample,
-- so a plan summary that arrived before it cannot write its sample back.
ALTER TABLE playback_connections
    ADD COLUMN limit_expires_at timestamptz,
    ADD COLUMN limit_expiry_observed_at timestamptz,
    ADD COLUMN limit_strikes integer NOT NULL DEFAULT 0 CHECK (limit_strikes >= 0),
    ADD COLUMN strike_observed_at timestamptz,
    ADD COLUMN sample_cleared_at timestamptz;

-- +goose Down
ALTER TABLE playback_connections
    DROP COLUMN limit_expires_at,
    DROP COLUMN limit_expiry_observed_at,
    DROP COLUMN limit_strikes,
    DROP COLUMN strike_observed_at,
    DROP COLUMN sample_cleared_at;
