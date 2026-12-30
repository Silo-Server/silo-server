-- +goose NO TRANSACTION
-- Scans match a library by claiming a few queue rows at a time in this exact
-- order. The indexes these replace sort last_attempted_at NULLS LAST and do not
-- lead with the library, so each claim checked and sorted the whole backlog.
--
-- The movie queue also compares each file with its library's misplaced-series
-- roots. The partial index spares it every other skipped root, of which a scan
-- records one for most ordinary movie folders.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_movie_match_queue_claim_order;
CREATE INDEX CONCURRENTLY idx_movie_match_queue_claim_order
    ON public.movie_match_queue (media_folder_id, available_at, last_attempted_at NULLS FIRST, media_file_id)
    WHERE state = 'pending';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_series_root_match_queue_claim_order;
CREATE INDEX CONCURRENTLY idx_series_root_match_queue_claim_order
    ON public.series_root_match_queue (media_folder_id, available_at, last_attempted_at NULLS FIRST, observed_root_path)
    WHERE state = 'pending';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_skipped_media_roots_misplaced_series;
CREATE INDEX CONCURRENTLY idx_skipped_media_roots_misplaced_series
    ON public.skipped_media_roots (media_folder_id, root_path)
    WHERE reason = 'series_in_movie_library';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_movie_match_queue_claimable;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_series_root_match_queue_claimable;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_movie_match_queue_claimable;
CREATE INDEX CONCURRENTLY idx_movie_match_queue_claimable
    ON public.movie_match_queue (available_at, last_attempted_at, media_folder_id, media_file_id)
    WHERE state = 'pending';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_series_root_match_queue_claimable;
CREATE INDEX CONCURRENTLY idx_series_root_match_queue_claimable
    ON public.series_root_match_queue (available_at, last_attempted_at, media_folder_id, observed_root_path)
    WHERE state = 'pending';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_movie_match_queue_claim_order;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_series_root_match_queue_claim_order;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_skipped_media_roots_misplaced_series;
