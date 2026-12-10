-- +goose Up
-- Escalating learned-limit TTLs and strike history for playback connection recovery.
-- limit_kbps and observed_at stay paired (both NULL when cleared) so older replicas
-- running during a rolling deploy never scan a NULL limit_kbps.
ALTER TABLE playback_connections
    ADD COLUMN limit_expires_at timestamptz,
    ADD COLUMN limit_strikes integer NOT NULL DEFAULT 0 CHECK (limit_strikes >= 0),
    ADD COLUMN strike_observed_at timestamptz;

-- +goose Down
ALTER TABLE playback_connections
    DROP COLUMN limit_expires_at,
    DROP COLUMN limit_strikes,
    DROP COLUMN strike_observed_at;
