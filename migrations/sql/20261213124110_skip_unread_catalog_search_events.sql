-- +goose Up
-- Queue a search event only for a change the search document can read.
--
-- An episode's search document reads content_id, series_id (the join to its
-- series), title, episode_number, air_date, and its episode_libraries rows. The
-- update trigger now ignores every other column of the row. The compare still
-- drops named columns from the whole row, so a column added later stays covered
-- until it is listed here.
--
-- A library link's search document reads which libraries a title is in, not
-- when it was first seen. The update triggers of media_item_libraries and
-- episode_libraries queue an upsert only for a title whose (title, library)
-- pairs differ between the old and new rows. PostgreSQL rejects UPDATE OF
-- <columns> on a trigger with transition tables, so the pair compare stays in
-- the function body.
--
-- Each statement runs through EXECUTE so it is planned with the transition
-- tables' real row counts. A static statement keeps the plan from the first call
-- on the connection, usually a one-row update, and that plan joins old_rows to
-- new_rows with a nested loop: a rewrite of a series with thousands of rows then
-- compares every row with every other one.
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

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_item_library_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', changed.content_id, ''
    FROM (
        (SELECT content_id, media_folder_id FROM old_rows
         EXCEPT
         SELECT content_id, media_folder_id FROM new_rows)
        UNION ALL
        (SELECT content_id, media_folder_id FROM new_rows
         EXCEPT
         SELECT content_id, media_folder_id FROM old_rows)
    ) changed
    GROUP BY changed.content_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_episode_library_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    EXECUTE $sql$
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', changed.episode_id, ''
    FROM (
        (SELECT episode_id, media_folder_id FROM old_rows
         EXCEPT
         SELECT episode_id, media_folder_id FROM new_rows)
        UNION ALL
        (SELECT episode_id, media_folder_id FROM new_rows
         EXCEPT
         SELECT episode_id, media_folder_id FROM old_rows)
    ) changed
    GROUP BY changed.episode_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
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
       OR to_jsonb(new_rows) - 'updated_at' - 'still_path' - 'still_source_path' - 'still_thumbhash'
          IS DISTINCT FROM to_jsonb(old_rows) - 'updated_at' - 'still_path' - 'still_source_path' - 'still_thumbhash'
    GROUP BY new_rows.content_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_item_library_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', content_id, ''
    FROM (
        SELECT content_id FROM old_rows
        UNION
        SELECT content_id FROM new_rows
    ) changed;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_search_capture_episode_library_update()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN RETURN NULL; END IF;
    INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
    SELECT 'meilisearch', 'upsert', episode_id, ''
    FROM (
        SELECT episode_id FROM old_rows
        UNION
        SELECT episode_id FROM new_rows
    ) changed;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
