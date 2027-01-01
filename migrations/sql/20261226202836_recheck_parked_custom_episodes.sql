-- +goose Up
-- Run after the column migration commits so the episode table remains
-- readable while we find affected series.
-- Older releases discarded the IDs. Ask once per series for a fresh list
-- instead of waking every parked episode. The normal sweep decides which
-- episodes still need work. Leave saved matches, leases and earlier runs alone.
-- A new row starts at the terminal attempt count, so a series that stays
-- incomplete is parked again after this one refresh.
INSERT INTO metadata_refresh_debt (target_type, content_id, reason_mask, priority, attempt_count, next_refresh_at)
SELECT DISTINCT 'item', e.series_id, 1, 300, 3, now() + interval '1 hour'
FROM metadata_refresh_debt d
JOIN episodes e ON e.content_id = d.content_id
WHERE d.target_type = 'episode' AND d.reason_mask = 1 AND d.attempt_count >= 3
  AND e.metadata_source = 'provider'
  AND COALESCE(e.tmdb_id, '') = '' AND COALESCE(e.tvdb_id, '') = '' AND COALESCE(e.imdb_id, '') = ''
  AND btrim(e.title) <> '' AND lower(btrim(e.title)) <> 'episode ' || e.episode_number AND e.air_date IS NOT NULL AND e.runtime > 0 AND COALESCE(e.still_path, '') <> ''
  AND EXISTS (
      SELECT 1 FROM episode_libraries el JOIN media_folders f ON f.id = el.media_folder_id
      WHERE el.episode_id = e.content_id AND f.enabled
  )
ON CONFLICT (target_type, content_id) DO UPDATE
SET next_refresh_at = EXCLUDED.next_refresh_at, updated_at = now()
WHERE metadata_refresh_debt.match_folder_id IS NULL
  AND metadata_refresh_debt.claimed_at IS NULL
  AND metadata_refresh_debt.next_refresh_at > EXCLUDED.next_refresh_at;

-- +goose Down
-- A scheduled refresh may already have run.
SELECT 1;
