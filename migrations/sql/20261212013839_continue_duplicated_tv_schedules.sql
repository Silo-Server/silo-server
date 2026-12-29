-- +goose Up
-- A disabled copy has no timeline. Its first build can continue the
-- original's schedule if both channels still have the same rule.
ALTER TABLE tv_virtual_rules
    ADD COLUMN continue_from_channel_id text REFERENCES tv_channels (id) ON DELETE SET NULL;

-- +goose Down
ALTER TABLE tv_virtual_rules DROP COLUMN continue_from_channel_id;
