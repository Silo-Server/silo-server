-- +goose Up
-- +goose StatementBegin

-- Every file, episode and film a scan or match adds queues its change through
-- this function, one or two at a time. Postgres expects ten rows in an array it
-- doesn't know, so a kept plan looked dearer than a new one, and it planned the
-- INSERT and its three lookups again on every call. In a first scan that took
-- several times as long as running them.
--
-- A kept plan suits every call, since each lookup finds one row by content_id.
-- But Postgres also keeps one made while the tables are empty, until they are
-- next analyzed. Sequential scans are off so that it can't read them whole for
-- every later change.
CREATE OR REPLACE FUNCTION public.catalog_item_change_queue(
    queue_change text, item_ids text[], episode_ids text[], library_ids integer[]
)
RETURNS void
LANGUAGE sql
SET plan_cache_mode = 'force_generic_plan'
SET enable_seqscan = off
AS $$
    -- Scalar lookups by primary key, not joins: a bulk statement then costs
    -- one or two index probes per row, and the planner cannot turn a
    -- misestimated row count into a scan of the catalog per row. Each asks for
    -- its row by range and in order, because only an index that starts with
    -- content_id can answer that. With an equality, any index that contains
    -- content_id looks as cheap while the tables are empty.
    INSERT INTO public.catalog_item_change_events (content_id, library_id, change)
    SELECT DISTINCT coalesce(q.episode_id, q.item_id), q.library_id, queue_change
    FROM unnest(item_ids, episode_ids, library_ids) AS q(item_id, episode_id, library_id)
    WHERE CASE
        WHEN q.episode_id IS NOT NULL THEN coalesce((
            SELECT s.type
            FROM (
                SELECT e.series_id FROM public.episodes e
                WHERE e.content_id >= q.episode_id AND e.content_id <= q.episode_id
                ORDER BY e.content_id LIMIT 1
            ) ep
            CROSS JOIN LATERAL (
                SELECT m.type FROM public.media_items m
                WHERE m.content_id >= ep.series_id AND m.content_id <= ep.series_id
                ORDER BY m.content_id LIMIT 1
            ) s
        ), 'series') = 'series'
        WHEN q.item_id IS NOT NULL THEN coalesce((
            SELECT m.type FROM public.media_items m
            WHERE m.content_id >= q.item_id AND m.content_id <= q.item_id
            ORDER BY m.content_id LIMIT 1
        ), 'movie') IN ('movie', CASE WHEN queue_change = 'files_changed' THEN 'movie' ELSE 'series' END)
        ELSE false
    END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.catalog_item_change_queue(
    queue_change text, item_ids text[], episode_ids text[], library_ids integer[]
)
RETURNS void
LANGUAGE sql
AS $$
    -- Scalar lookups by primary key, not joins: a bulk statement then costs
    -- one or two index probes per row, and the planner cannot turn a
    -- misestimated row count into a scan of the catalog per row.
    INSERT INTO public.catalog_item_change_events (content_id, library_id, change)
    SELECT DISTINCT coalesce(q.episode_id, q.item_id), q.library_id, queue_change
    FROM unnest(item_ids, episode_ids, library_ids) AS q(item_id, episode_id, library_id)
    WHERE CASE
        WHEN q.episode_id IS NOT NULL THEN coalesce((
            SELECT s.type FROM public.media_items s
            WHERE s.content_id = (SELECT e.series_id FROM public.episodes e WHERE e.content_id = q.episode_id)
        ), 'series') = 'series'
        WHEN q.item_id IS NOT NULL THEN coalesce((
            SELECT m.type FROM public.media_items m WHERE m.content_id = q.item_id
        ), 'movie') IN ('movie', CASE WHEN queue_change = 'files_changed' THEN 'movie' ELSE 'series' END)
        ELSE false
    END
$$;
-- +goose StatementEnd
