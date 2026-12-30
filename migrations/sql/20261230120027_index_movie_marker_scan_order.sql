-- +goose NO TRANSACTION
-- +goose Up
-- Drop an invalid index left by an interrupted concurrent build.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_movie_marker_scan_order;
CREATE INDEX CONCURRENTLY idx_media_files_movie_marker_scan_order
    ON public.media_files (created_at DESC, id DESC)
    WHERE episode_id IS NULL AND missing_since IS NULL
      AND COALESCE(extra_id, '') = '' AND COALESCE(presentation_part_total, 1) <= 1;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_movie_marker_scan_order;
