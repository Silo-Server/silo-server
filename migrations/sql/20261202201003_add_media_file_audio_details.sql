-- +goose Up
-- duration is whole seconds, which a multi-file audiobook sums into a drift
-- of seconds by its last part. precise_duration keeps the probe's fractional
-- length; NULL until the file is probed again. audio_details holds what the
-- probe read about an audio-only file beyond the flat columns (format name,
-- time base, channel layout, stream language, cover art codec, tags), which
-- the Audiobookshelf-compatible API reports per file.
ALTER TABLE media_files
    ADD COLUMN precise_duration double precision,
    ADD COLUMN audio_details jsonb;

-- +goose Down
ALTER TABLE media_files
    DROP COLUMN IF EXISTS audio_details,
    DROP COLUMN IF EXISTS precise_duration;
