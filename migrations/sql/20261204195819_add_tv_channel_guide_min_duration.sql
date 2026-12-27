-- +goose Up
-- The shortest program a channel's guide row shows by itself, in seconds. A
-- run of consecutive programs each shorter than it reads as one entry in the
-- guide. 0 turns that off. Existing channels get the default, five minutes.
ALTER TABLE tv_channels
    ADD COLUMN guide_min_duration_seconds integer NOT NULL DEFAULT 300,
    ADD CONSTRAINT tv_channels_guide_min_duration_check CHECK (guide_min_duration_seconds BETWEEN 0 AND 3600);

-- +goose Down
ALTER TABLE tv_channels
    DROP CONSTRAINT tv_channels_guide_min_duration_check,
    DROP COLUMN guide_min_duration_seconds;
