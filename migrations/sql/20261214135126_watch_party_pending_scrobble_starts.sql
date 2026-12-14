-- +goose NO TRANSACTION

-- +goose Up
-- Only the small set of undelivered party starts needs a recovery scan.
-- An interrupted build can leave an invalid index. Drop it concurrently
-- on retry so playback writes can continue during cleanup.
DROP INDEX CONCURRENTLY IF EXISTS public.watch_provider_party_start_pending_idx;
CREATE INDEX CONCURRENTLY watch_provider_party_start_pending_idx
    ON public.watch_provider_scrobble_sessions (updated_at, playback_session_id)
    WHERE last_action IN ('party_start_pending','party_start_sending') AND stop_sent_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.watch_provider_party_start_pending_idx;
