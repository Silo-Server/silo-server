-- +goose NO TRANSACTION

-- +goose Up
-- Every local session an Audiobookshelf client syncs (/session/local,
-- /session/local-all) is recorded once per client session, so each sync
-- looks up the profile's rows for its client session, closed ones included.
-- Only rows from local sessions carry a client_session_id, so the index stays
-- small next to the table.

-- A failed concurrent build can leave an invalid index. Keep retry cleanup
-- outside a transaction so it cannot take a blocking ordinary index-drop lock.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_abs_playback_sessions_client_session;

CREATE INDEX CONCURRENTLY idx_abs_playback_sessions_client_session
    ON public.abs_playback_sessions (user_id, profile_id, client_session_id)
    WHERE client_session_id IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_abs_playback_sessions_client_session;
