-- +goose NO TRANSACTION
-- +goose Up
-- The hourly translation cap counts a user's recent translate and
-- transcribe_translate jobs on every such enqueue, inside the per-user quota
-- lock. Job rows are never deleted, and subtitle_ai_jobs_quota_idx covers only
-- the transcription kinds, so this partial index keeps that count to the
-- rolling window instead of the user's whole job history.
--
-- CONCURRENTLY avoids blocking job writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. The index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.subtitle_ai_jobs_translate_quota_idx;
CREATE INDEX CONCURRENTLY subtitle_ai_jobs_translate_quota_idx
    ON public.subtitle_ai_jobs (requested_by, created_at)
    WHERE kind IN ('translate', 'transcribe_translate');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.subtitle_ai_jobs_translate_quota_idx;
