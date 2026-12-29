-- +goose Up
-- A channel's color: one of a fixed set of names the server validates
-- (internal/tv ChannelColors), or '' for none. A client draws the channel's
-- tile in it when the channel has no logo. The logo itself is the storage key
-- in artwork_ref, which the table already has.
ALTER TABLE tv_channels
    ADD COLUMN color text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE tv_channels
    DROP COLUMN color;
