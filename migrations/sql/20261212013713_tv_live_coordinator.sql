-- +goose Up
-- Every API process uses this one lease, even without a peer address.
-- No viewer or session data belongs here.
CREATE TABLE tv_live_coordinator (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    owner_id text NOT NULL,
    peer_url text NOT NULL,
    expires_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE tv_live_coordinator;
