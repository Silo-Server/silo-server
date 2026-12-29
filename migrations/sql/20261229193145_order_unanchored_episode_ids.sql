-- +goose NO TRANSACTION
-- +goose Up
-- Order the existing index by episode ID for first/last seeks. Include
-- every local episode, even if an ID happens to match the provider pattern.
-- Keep the old index available during the concurrent build. A failed build
-- can leave an invalid staging index, so drop it before retrying.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored_next;
CREATE INDEX CONCURRENTLY idx_episodes_series_unanchored_next
ON public.episodes (series_id, content_id)
WHERE NOT starts_with(series_id, 'series-')
   OR NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored;
ALTER INDEX public.idx_episodes_series_unanchored_next RENAME TO idx_episodes_series_unanchored;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored_next;
CREATE INDEX CONCURRENTLY idx_episodes_series_unanchored_next
ON public.episodes (series_id) INCLUDE (content_id)
WHERE NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored;
ALTER INDEX public.idx_episodes_series_unanchored_next RENAME TO idx_episodes_series_unanchored;
