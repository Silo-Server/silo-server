-- +goose NO TRANSACTION
-- Every API server reads the recently stopped attempts every 15 seconds to
-- restore stop markers Redis never received.

-- +goose Up
-- A failed CREATE INDEX CONCURRENTLY leaves an invalid index that an
-- IF NOT EXISTS retry would keep. Drop only that one before building it.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        JOIN pg_index i ON i.indexrelid = c.oid
        WHERE n.nspname = 'public'
          AND c.relname = 'idx_playback_v3_attempts_stopped'
          AND NOT i.indisvalid
    ) THEN
        DROP INDEX public.idx_playback_v3_attempts_stopped;
    END IF;
END;
$$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_playback_v3_attempts_stopped
    ON public.playback_v3_attempts (stopped_at) WHERE stopped_at IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_playback_v3_attempts_stopped;
