-- +goose NO TRANSACTION

-- +goose Up
-- Old starts have no verifiable destination. Never infer one from the
-- connection at upgrade time: the viewer may already have linked another account.
ALTER TABLE public.watch_provider_scrobble_sessions
    ADD COLUMN IF NOT EXISTS party_provider_account_id text,
    ADD COLUMN IF NOT EXISTS party_start_uncertain boolean NOT NULL DEFAULT false;

-- An interrupted build can leave an invalid index. Drop it concurrently
-- on retry so playback writes can continue during cleanup.
DROP INDEX CONCURRENTLY IF EXISTS public.watch_provider_party_stop_pending_idx;
CREATE INDEX CONCURRENTLY watch_provider_party_stop_pending_idx
    ON public.watch_provider_scrobble_sessions (updated_at, playback_session_id)
    WHERE last_action IN ('party_stop_pending','party_stop_sending') AND stop_sent_at IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.watch_provider_party_stop_pending_idx;
ALTER TABLE public.watch_provider_scrobble_sessions
    DROP COLUMN IF EXISTS party_start_uncertain,
    DROP COLUMN IF EXISTS party_provider_account_id;
