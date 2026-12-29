-- +goose Up
-- The server's own MKV and MP4 reader (added 2026-12-11) stored HE-AAC as
-- AAC-LC at half its sample rate when the file's header didn't mention it.
-- HE-AAC's core normally runs at 24 kHz or less. A row without a probe source
-- is probed again by the next scan, or when the title is opened or played, and
-- keeps its details until then.
UPDATE public.media_files
SET probe_source = NULL
WHERE probe_updated_at >= TIMESTAMPTZ '2026-12-11 00:00:00+00'
  AND file_path ~* '\.(mkv|webm|mp4|m4v|mov)$'
  AND jsonb_path_exists(audio_tracks,
      '$[*] ? (@.codec == "aac" && @.profile == "LC" && @.sample_rate > 0 && @.sample_rate <= 24000)');

-- +goose Down
SELECT 1;
