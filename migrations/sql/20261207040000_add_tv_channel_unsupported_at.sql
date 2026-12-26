-- +goose Up
-- When the server found, by opening its stream, that it cannot play a live
-- channel. unsupported_reason and the codec columns say what it found; this
-- says when, so the finding can lapse and the stream be tried again. NULL
-- for a channel with no mark and for one its source's own lineup marks,
-- whose mark has no age.
ALTER TABLE tv_channels ADD COLUMN unsupported_at timestamptz;

-- +goose Down
ALTER TABLE tv_channels DROP COLUMN unsupported_at;
