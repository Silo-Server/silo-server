-- +goose Up
-- An episode's search document reads none of its still columns, so an update
-- that changes only the still image queues no search event. The compare drops
-- named columns from the whole row, so columns added later stay covered.
--
-- Both statements run through EXECUTE so each call is planned with the
-- transition tables' real row counts. A static statement keeps the plan from
-- the first call on the connection, usually a one-row update, and that plan
-- joins old_rows to new_rows with a nested loop: a rewrite of a series with
-- thousands of episodes then compares every row with every other one.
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
       OR to_jsonb(new_rows) - 'updated_at' IS DISTINCT FROM to_jsonb(old_rows) - 'updated_at'
    GROUP BY new_rows.content_id
    $sql$;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
