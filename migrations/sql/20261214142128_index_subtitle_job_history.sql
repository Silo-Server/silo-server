-- +goose NO TRANSACTION
-- +goose Up
-- The admin history reads the newest outcomes across all accounts and files.
-- Drop any invalid index left by an interrupted concurrent build before retrying.
DROP INDEX CONCURRENTLY IF EXISTS public.subtitle_ai_jobs_history_idx;
CREATE INDEX CONCURRENTLY subtitle_ai_jobs_history_idx
    ON public.subtitle_ai_jobs (updated_at DESC, id DESC)
    WHERE status IN ('completed', 'failed');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.subtitle_ai_jobs_history_idx;
