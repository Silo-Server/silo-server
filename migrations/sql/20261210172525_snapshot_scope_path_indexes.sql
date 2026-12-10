-- +goose NO TRANSACTION

-- +goose Up
-- Scan scope reads bound their path range with ~>=~ / ~<~ on these indexes;
-- en_US.utf8 btrees cannot serve those operators. The group-locations
-- pattern index also serves the plain lookups the old index served.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_scanned_media_groups_folder_sample_root_pattern;
CREATE INDEX CONCURRENTLY idx_scanned_media_groups_folder_sample_root_pattern
    ON public.scanned_media_groups (media_folder_id, sample_observed_root_path text_pattern_ops);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_observed_media_locations_folder_observed_root_pattern;
CREATE INDEX CONCURRENTLY idx_observed_media_locations_folder_observed_root_pattern
    ON public.observed_media_locations (media_folder_id, observed_root_path text_pattern_ops);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_group_locations_folder_observed_root_pattern;
CREATE INDEX CONCURRENTLY idx_media_group_locations_folder_observed_root_pattern
    ON public.media_group_locations (media_folder_id, observed_root_path text_pattern_ops);

DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_group_locations_observed_root;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_media_group_locations_observed_root
    ON public.media_group_locations (media_folder_id, observed_root_path);
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_group_locations_folder_observed_root_pattern;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_observed_media_locations_folder_observed_root_pattern;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_scanned_media_groups_folder_sample_root_pattern;
