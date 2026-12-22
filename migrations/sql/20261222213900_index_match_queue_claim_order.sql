-- +goose NO TRANSACTION
-- Scans match a library by claiming a few queue rows at a time in this exact
-- order. The indexes these replace sort last_attempted_at NULLS LAST and do not
-- lead with the library, so each claim checked and sorted the whole backlog.
--
-- The movie queue also compares each file with its library's misplaced-series
-- roots. The partial index spares it every other skipped root, of which a scan
-- records one for most ordinary movie folders.

-- +goose Up
-- A failed CREATE INDEX CONCURRENTLY leaves an invalid index that an
-- IF NOT EXISTS retry would keep. Drop only those before building them.
-- +goose StatementBegin
DO $$
DECLARE
    idx regclass;
BEGIN
    FOR idx IN
        SELECT i.indexrelid::regclass
        FROM pg_index i
        JOIN pg_class c ON c.oid = i.indexrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND c.relname IN ('idx_movie_match_queue_claim_order',
                            'idx_series_root_match_queue_claim_order',
                            'idx_skipped_media_roots_misplaced_series')
          AND NOT i.indisvalid
    LOOP
        EXECUTE format('DROP INDEX %s', idx);
    END LOOP;
END;
$$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_movie_match_queue_claim_order
    ON public.movie_match_queue (media_folder_id, available_at, last_attempted_at NULLS FIRST, media_file_id)
    WHERE state = 'pending';
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_series_root_match_queue_claim_order
    ON public.series_root_match_queue (media_folder_id, available_at, last_attempted_at NULLS FIRST, observed_root_path)
    WHERE state = 'pending';
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_skipped_media_roots_misplaced_series
    ON public.skipped_media_roots (media_folder_id, root_path)
    WHERE reason = 'series_in_movie_library';
DROP INDEX CONCURRENTLY IF EXISTS public.idx_movie_match_queue_claimable;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_series_root_match_queue_claimable;

-- +goose Down
-- Dropping first also clears an invalid index left by an interrupted run.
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
