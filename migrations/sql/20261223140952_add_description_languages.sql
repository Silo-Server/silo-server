-- +goose NO TRANSACTION

-- +goose Up
-- The language a description is written in when it is not the row's
-- default_metadata_language: a refresh that finds no text in that language
-- stores the fallback or original language's text instead. Empty means the
-- row's language, which is also what rows stored before this column read as,
-- since the language of their text was never recorded. A manual or full library
-- refresh writes the text again and records it; a scheduled one skips text that
-- is already stored.
--
-- Constant defaults are catalog-only changes and rewrite no row. Each ALTER
-- needs a brief ACCESS EXCLUSIVE lock. Waiting for it behind a long reader
-- would queue every later read of the table, so the wait is bounded: past a
-- minute the migration fails and the next start tries again. The file runs
-- without a wrapping transaction so one table's lock is released before the
-- next is requested, and every statement is safe to re-run after a partial
-- failure.
--
-- The function comes first, so that no write to a new column is taken for a
-- change to an episode's search document.
SET lock_timeout = '1min';

-- No search document reads an episode's text language, so the update trigger of
-- 20261213124110_skip_unread_catalog_search_events.sql ignores it as well.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_episode_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'delete', old_rows.content_id, ''
    FROM old_rows
    LEFT JOIN new_rows ON new_rows.content_id = old_rows.content_id
    WHERE new_rows.content_id IS NULL
    GROUP BY old_rows.content_id
    $sql$;

    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', new_rows.content_id, ''
    FROM new_rows
    LEFT JOIN old_rows ON old_rows.content_id = new_rows.content_id
    WHERE old_rows.content_id IS NULL
       OR to_jsonb(new_rows) - ARRAY[
              'updated_at', 'created_at', 'season_number', 'season_id', 'overview', 'runtime',
              'rating_imdb', 'rating_tmdb', 'imdb_id', 'tmdb_id', 'tvdb_id',
              'still_path', 'still_source_path', 'still_thumbhash',
              'metadata_s3_path', 'metadata_etag', 'metadata_source', 'default_metadata_language',
              'podcast_guid', 'podcast_audio_url', 'locked_fields',
              'sort_title', 'original_title', 'tagline',
              'file_season_number', 'file_episode_number',
              'provider_numbering', 'provider_season_number', 'provider_episode_number', 'unlisted',
              'overview_language'
          ]::text[]
          IS DISTINCT FROM to_jsonb(old_rows) - ARRAY[
              'updated_at', 'created_at', 'season_number', 'season_id', 'overview', 'runtime',
              'rating_imdb', 'rating_tmdb', 'imdb_id', 'tmdb_id', 'tvdb_id',
              'still_path', 'still_source_path', 'still_thumbhash',
              'metadata_s3_path', 'metadata_etag', 'metadata_source', 'default_metadata_language',
              'podcast_guid', 'podcast_audio_url', 'locked_fields',
              'sort_title', 'original_title', 'tagline',
              'file_season_number', 'file_episode_number',
              'provider_numbering', 'provider_season_number', 'provider_episode_number', 'unlisted',
              'overview_language'
          ]::text[]
    GROUP BY new_rows.content_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

ALTER TABLE public.media_items
    ADD COLUMN IF NOT EXISTS overview_language text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS tagline_language text NOT NULL DEFAULT '';

ALTER TABLE public.seasons
    ADD COLUMN IF NOT EXISTS overview_language text NOT NULL DEFAULT '';

ALTER TABLE public.episodes
    ADD COLUMN IF NOT EXISTS overview_language text NOT NULL DEFAULT '';

RESET lock_timeout;

-- +goose Down
SET lock_timeout = '1min';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_episode_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'delete', old_rows.content_id, ''
    FROM old_rows
    LEFT JOIN new_rows ON new_rows.content_id = old_rows.content_id
    WHERE new_rows.content_id IS NULL
    GROUP BY old_rows.content_id
    $sql$;

    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', new_rows.content_id, ''
    FROM new_rows
    LEFT JOIN old_rows ON old_rows.content_id = new_rows.content_id
    WHERE old_rows.content_id IS NULL
       OR to_jsonb(new_rows) - ARRAY[
              'updated_at', 'created_at', 'season_number', 'season_id', 'overview', 'runtime',
              'rating_imdb', 'rating_tmdb', 'imdb_id', 'tmdb_id', 'tvdb_id',
              'still_path', 'still_source_path', 'still_thumbhash',
              'metadata_s3_path', 'metadata_etag', 'metadata_source', 'default_metadata_language',
              'podcast_guid', 'podcast_audio_url', 'locked_fields',
              'sort_title', 'original_title', 'tagline',
              'file_season_number', 'file_episode_number',
              'provider_numbering', 'provider_season_number', 'provider_episode_number', 'unlisted'
          ]::text[]
          IS DISTINCT FROM to_jsonb(old_rows) - ARRAY[
              'updated_at', 'created_at', 'season_number', 'season_id', 'overview', 'runtime',
              'rating_imdb', 'rating_tmdb', 'imdb_id', 'tmdb_id', 'tvdb_id',
              'still_path', 'still_source_path', 'still_thumbhash',
              'metadata_s3_path', 'metadata_etag', 'metadata_source', 'default_metadata_language',
              'podcast_guid', 'podcast_audio_url', 'locked_fields',
              'sort_title', 'original_title', 'tagline',
              'file_season_number', 'file_episode_number',
              'provider_numbering', 'provider_season_number', 'provider_episode_number', 'unlisted'
          ]::text[]
    GROUP BY new_rows.content_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

ALTER TABLE public.episodes
    DROP COLUMN IF EXISTS overview_language;

ALTER TABLE public.seasons
    DROP COLUMN IF EXISTS overview_language;

ALTER TABLE public.media_items
    DROP COLUMN IF EXISTS overview_language,
    DROP COLUMN IF EXISTS tagline_language;

RESET lock_timeout;
