-- +goose Up
CREATE TABLE media_transfers (
    id             BIGSERIAL PRIMARY KEY,
    publisher_id   TEXT        NOT NULL,
    transfer_key   TEXT        NOT NULL,
    user_id        INTEGER     NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id     TEXT        NOT NULL DEFAULT '',
    media_file_id  INTEGER     NOT NULL,
    content_id     TEXT        NOT NULL DEFAULT '',
    episode_id     TEXT        NOT NULL DEFAULT '',
    file_size      BIGINT      NOT NULL DEFAULT 0,
    route          TEXT        NOT NULL,
    node_id        TEXT        NOT NULL DEFAULT '',
    client_ip      TEXT        NOT NULL DEFAULT '',
    client_name    TEXT        NOT NULL DEFAULT '',
    client_version TEXT        NOT NULL DEFAULT '',
    user_agent     TEXT        NOT NULL DEFAULT '',
    device_id      TEXT        NOT NULL DEFAULT '',
    bytes_sent     BIGINT      NOT NULL DEFAULT 0,
    request_count  BIGINT      NOT NULL DEFAULT 0,
    open_requests  INTEGER     NOT NULL DEFAULT 0,
    started_at     TIMESTAMPTZ NOT NULL,
    last_byte_at   TIMESTAMPTZ,
    sequence       BIGINT      NOT NULL,
    seen_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at       TIMESTAMPTZ,
    UNIQUE (publisher_id, transfer_key, started_at)
);
COMMENT ON TABLE media_transfers IS
    'Media files sent outside a playback session (downloads and file reads), as the servers measured them.';
COMMENT ON COLUMN media_transfers.publisher_id IS
    'Stream telemetry publisher that counted the bytes: one server process.';
CREATE INDEX media_transfers_live_idx ON media_transfers (seen_at) WHERE ended_at IS NULL;
COMMENT ON COLUMN media_transfers.sequence IS
    'Number of the publisher''s snapshot these counts come from; orders two saves of one row.';
COMMENT ON COLUMN media_transfers.seen_at IS
    'When the row was last saved, on the database clock.';
CREATE INDEX media_transfers_started_idx ON media_transfers (started_at DESC, id DESC);
CREATE INDEX media_transfers_user_idx ON media_transfers (user_id, started_at DESC, id DESC);
CREATE INDEX media_transfers_ended_idx ON media_transfers (ended_at) WHERE ended_at IS NOT NULL;

-- +goose Down
DROP TABLE media_transfers;
