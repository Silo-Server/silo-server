-- +goose Up
CREATE TABLE download_transfers (
    id            TEXT PRIMARY KEY,
    user_id       INTEGER     NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id    TEXT        NOT NULL,
    client_key    TEXT        NOT NULL,
    media_file_id INTEGER     NOT NULL,
    download_id   TEXT        NOT NULL DEFAULT '',
    charged_at    TIMESTAMPTZ,
    expires_at    TIMESTAMPTZ NOT NULL,
    UNIQUE (user_id, profile_id, client_key, media_file_id)
);
COMMENT ON TABLE download_transfers IS
    'Files being sent as downloads, and the direct downloads charged to an account''s period quota.';
COMMENT ON COLUMN download_transfers.expires_at IS
    'Until when the transfer holds one of its account''s concurrent download slots.';
COMMENT ON COLUMN download_transfers.charged_at IS
    'When the period quota was charged; NULL for a registered download, which its downloads row charges.';
CREATE INDEX download_transfers_expires_idx ON download_transfers (expires_at);

-- +goose Down
DROP TABLE download_transfers;
