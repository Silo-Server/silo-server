-- +goose Up
-- Active API addresses used for admission. No viewer or session data.
CREATE TABLE tv_live_peers (
    owner_id text PRIMARY KEY,
    peer_url text NOT NULL,
    expires_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE tv_live_peers;
