-- +goose Up
-- +goose StatementBegin
-- The hourly translation cap counts a user's recent translate and
-- transcribe_translate jobs on every such enqueue, inside the per-user quota
-- lock. Job rows are never deleted, and subtitle_ai_jobs_quota_idx covers only
-- the transcription kinds, so this partial index keeps that count to the
-- rolling window instead of the user's whole job history.
CREATE INDEX subtitle_ai_jobs_translate_quota_idx
    ON public.subtitle_ai_jobs (requested_by, created_at)
    WHERE kind IN ('translate', 'transcribe_translate');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS subtitle_ai_jobs_translate_quota_idx;
-- +goose StatementEnd
