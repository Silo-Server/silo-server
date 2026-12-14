-- +goose NO TRANSACTION

-- +goose Up
-- Only the small set of undelivered party starts needs a recovery scan.
-- Clean up an interrupted concurrent build before retrying.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_index
        WHERE indexrelid = to_regclass('public.watch_provider_party_start_pending_idx')
          AND NOT indisvalid
    ) THEN
        DROP INDEX public.watch_provider_party_start_pending_idx;
    END IF;
END;
$$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS watch_provider_party_start_pending_idx
    ON public.watch_provider_scrobble_sessions (updated_at, playback_session_id)
    WHERE last_action IN ('party_start_pending','party_start_sending') AND stop_sent_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.watch_provider_party_start_pending_idx;
