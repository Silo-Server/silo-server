-- +goose Up
CREATE TABLE download_transfers (
    id             TEXT PRIMARY KEY,
    user_id        INTEGER     NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id     TEXT        NOT NULL,
    client_key     TEXT        NOT NULL,
    media_file_id  INTEGER     NOT NULL,
    download_id    TEXT        NOT NULL DEFAULT '',
    charged_at     TIMESTAMPTZ,
    expires_at     TIMESTAMPTZ NOT NULL,
    open_responses INTEGER     NOT NULL DEFAULT 1,
    sent           BOOLEAN     NOT NULL DEFAULT false,
    settled        BOOLEAN     NOT NULL DEFAULT false,
    UNIQUE (user_id, profile_id, client_key, media_file_id)
);
COMMENT ON TABLE download_transfers IS
    'Files being sent as downloads, and what they count for in an account''s period quota.';
COMMENT ON COLUMN download_transfers.expires_at IS
    'Until when the transfer holds one of its account''s concurrent download slots.';
COMMENT ON COLUMN download_transfers.charged_at IS
    'When the account first paid for the file in the period quota; NULL when it got none of the file.';
COMMENT ON COLUMN download_transfers.open_responses IS
    'Responses that share the slot. A server that dies leaves its own in the count, and the slot then runs out.';
COMMENT ON COLUMN download_transfers.sent IS
    'Whether the client got any of the file since it last took the slot.';
COMMENT ON COLUMN download_transfers.settled IS
    'Whether the client got any of the file under the same charge before that, so that the charge stays.';
CREATE INDEX download_transfers_expires_idx ON download_transfers (expires_at);

-- +goose Down
DROP TABLE download_transfers;
