-- +goose NO TRANSACTION
-- +goose Up
-- Release the backfill's source and catalog locks before building these.
-- A canceled concurrent build can leave an invalid index behind on retry.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_resolution;
CREATE INDEX CONCURRENTLY idx_episode_catalog_entries_direct_resolution
ON public.episode_catalog_entries (
    media_folder_id,
    public.episode_catalog_file_order(CASE WHEN file_sort_override THEN direct_resolution_rank ELSE max_resolution_rank END, true),
    sort_key, episode_id
);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_bitrate;
CREATE INDEX CONCURRENTLY idx_episode_catalog_entries_direct_bitrate
ON public.episode_catalog_entries (
    media_folder_id,
    public.episode_catalog_file_order(CASE WHEN file_sort_override THEN direct_bitrate ELSE max_bitrate END, true),
    sort_key, episode_id
);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_resolution_asc;
CREATE INDEX CONCURRENTLY idx_episode_catalog_entries_direct_resolution_asc
ON public.episode_catalog_entries (
    media_folder_id,
    public.episode_catalog_file_order(CASE WHEN file_sort_override THEN direct_resolution_rank ELSE max_resolution_rank END, false),
    sort_key, episode_id
);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_bitrate_asc;
CREATE INDEX CONCURRENTLY idx_episode_catalog_entries_direct_bitrate_asc
ON public.episode_catalog_entries (
    media_folder_id,
    public.episode_catalog_file_order(CASE WHEN file_sort_override THEN direct_bitrate ELSE max_bitrate END, false),
    sort_key, episode_id
);

ANALYZE public.episode_catalog_entries;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_bitrate_asc;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_resolution_asc;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_bitrate;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_direct_resolution;
