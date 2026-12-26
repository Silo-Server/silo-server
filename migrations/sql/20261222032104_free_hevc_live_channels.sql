-- +goose Up
-- The server plays live channels whose video is HEVC. A channel it marked as
-- unplayable for that alone is free again. AC-4 audio still cannot be played,
-- so a mark with it stays. A tuner's lineup may also have marked an HEVC
-- channel for its copy protection, and the row does not say which it was: such
-- a mark is cleared too, and the next lineup refresh or start sets it again.
UPDATE tv_channels
SET unsupported_reason = '', unsupported_at = NULL, revision = revision + 1, updated_at = now()
WHERE source_id <> 'scheduled' AND unsupported_reason <> ''
  AND video_codec = 'hevc' AND audio_codec <> 'ac4';

-- +goose Down
-- Nothing to restore: an older server marks the channels again when it reads
-- the lineup or opens them.
SELECT 1;
