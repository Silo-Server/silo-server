-- +goose Up
-- A film kept in a show's folder in a mixed library could be linked to the
-- show, or the show's episodes to the film. The matcher skips a file whose
-- title is matched, so no scan corrects these links. Remove them and queue the
-- files, so that the match task links them again. Waiting for the next scan
-- could cost a title that is left without files: a full scan removes it before
-- it matches anything. Files whose kind an admin forced, or whose title an admin
-- ignored, keep their links. So does a video on a show unless its name clearly
-- makes it another title: a provider ID its folder doesn't have, or another year
-- with another title or with nothing else in the name. It could be the show's
-- sample, special or episode, and nothing would bring its link back. A Complete
-- Refresh of the show still moves a film left there to its own title.
-- updated_at stays, because scans read it as last seen on disk.
WITH unlinked AS (
  UPDATE media_files mf
  SET content_id = NULL, episode_id = NULL
  FROM media_folders folders, media_items mi
  WHERE folders.id = mf.media_folder_id
    AND lower(trim(folders.type)) = 'mixed'
    AND mi.content_id = mf.content_id
    AND mi.match_ignored_at IS NULL
    AND ((mf.base_type, mi.type) = ('series', 'movie') OR ((mf.base_type, mi.type) = ('movie', 'series')
      AND mf.identity_json->>'has_episode_shape' = 'false' AND ((
        regexp_replace(lower(mf.identity_json->>'stem_title'), '[[:space:][:punct:]]+', '', 'g')
          <> regexp_replace(lower(mf.identity_json->>'parent_title'), '[[:space:][:punct:]]+', '', 'g')
        AND EXISTS (
          SELECT 1 FROM regexp_match(mf.file_path, '(?i)[[({](tmdb|imdb|tvdb)(?:id)?[-=]([a-z0-9]+)[])}][^/]*$') AS tag
          WHERE regexp_replace(mf.file_path, '[^/]*$', '') !~* ('[[({]' || tag[1] || '(id)?[-=]' || tag[2] || '[])}]')
        )
      ) OR (
        mf.identity_json->>'stem_title' <> ''
        AND mf.identity_json->>'stem_year' NOT IN ('0', mf.identity_json->>'parent_year')
        AND (regexp_replace(lower(mf.identity_json->>'stem_title'), '[[:space:][:punct:]]+', '', 'g')
            <> regexp_replace(lower(mf.identity_json->>'parent_title'), '[[:space:][:punct:]]+', '', 'g')
          OR (mf.identity_json->>'parent_year' <> '0' AND mf.identity_json->>'stem_remainder' = ''))
      ))))
    AND mf.extra_id IS NULL
    AND NOT EXISTS (
      SELECT 1 FROM media_group_overrides o
      WHERE o.media_folder_id = mf.media_folder_id
        AND o.group_key_version = mf.group_key_version
        AND o.content_group_key = mf.content_group_key
        AND o.forced_type <> ''
    )
    AND NOT EXISTS (
      SELECT 1 FROM media_identity_overrides o
      WHERE o.media_folder_id = mf.media_folder_id
        AND ((o.scope = 'file' AND o.file_path = mf.file_path)
          OR (o.scope = 'root' AND o.root_path = mf.observed_root_path))
    )
  RETURNING mf.id, mf.media_folder_id, mf.observed_root_path, mf.base_type, mf.missing_since
), films AS (
  INSERT INTO movie_match_queue (media_file_id, media_folder_id)
  SELECT id, media_folder_id FROM unlinked WHERE base_type = 'movie' AND missing_since IS NULL
  ON CONFLICT (media_file_id) DO UPDATE
  SET state = 'pending', available_at = NOW(), parked_at = NULL, deterministic_attempt_count = 0,
      failure_kind = '', failure_detail = '{}'::jsonb, last_error = ''
  WHERE movie_match_queue.lease_token = ''
)
INSERT INTO series_root_match_queue (media_folder_id, observed_root_path)
SELECT DISTINCT media_folder_id, observed_root_path FROM unlinked
WHERE base_type = 'series' AND missing_since IS NULL AND observed_root_path <> ''
ON CONFLICT (media_folder_id, observed_root_path) DO UPDATE
SET state = 'pending', available_at = NOW(), parked_at = NULL, deterministic_attempt_count = 0,
    failure_kind = '', failure_detail = '{}'::jsonb, last_error = ''
WHERE series_root_match_queue.lease_token = '';

-- The same jobs claimed the film's group for the show, or the show's group for
-- the film. Drop those claims too, except where a file kept its link above.
DELETE FROM media_item_groups claim
USING media_folders folders, media_items mi
WHERE folders.id = claim.media_folder_id
  AND lower(trim(folders.type)) = 'mixed'
  AND mi.content_id = claim.content_id
  AND (split_part(claim.content_group_key, '|', 2), mi.type) IN (('movie', 'series'), ('series', 'movie'))
  AND NOT EXISTS (
    SELECT 1 FROM media_files mf
    WHERE mf.media_folder_id = claim.media_folder_id
      AND mf.group_key_version = claim.group_key_version
      AND mf.content_group_key = claim.content_group_key
      AND mf.content_id = claim.content_id
  );

-- A show whose job failed on the film can wait a day for its next attempt.
UPDATE series_root_match_queue q
SET state = 'pending', available_at = NOW(), parked_at = NULL, deterministic_attempt_count = 0,
    failure_kind = '', failure_detail = '{}'::jsonb, last_error = ''
FROM media_folders folders
WHERE folders.id = q.media_folder_id
  AND lower(trim(folders.type)) = 'mixed'
  AND q.lease_token = ''
  AND EXISTS (
    SELECT 1 FROM media_files film
    WHERE film.media_folder_id = q.media_folder_id
      AND film.observed_root_path = q.observed_root_path
      AND film.base_type = 'movie'
      AND film.missing_since IS NULL
      AND film.extra_id IS NULL
  );

-- +goose Down
SELECT 1;
