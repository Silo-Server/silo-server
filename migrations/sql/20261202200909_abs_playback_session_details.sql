-- Audiobookshelf playback sessions keep what the play started with, so the
-- session reads (GET /api/session/:id, /me/listening-sessions,
-- /me/listening-stats) return the PlaybackSession object Audiobookshelf
-- stores: the library, the client's device, the player, the play method, the
-- position the play started at, and the book's duration.
-- device_info is the Audiobookshelf deviceInfo JSON object the play returned.
--
-- abs_hidden_continue_series holds the series a profile removed from
-- Audiobookshelf's Continue Series shelf (GET
-- /api/me/series/:id/remove-from-continue-listening). Series have no table of
-- their own: series_id is the Audiobookshelf series id, the lowercased name.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE public.abs_playback_sessions
    ADD COLUMN IF NOT EXISTS library_id TEXT,
    ADD COLUMN IF NOT EXISTS device_info JSONB,
    ADD COLUMN IF NOT EXISTS media_player TEXT,
    ADD COLUMN IF NOT EXISTS play_method SMALLINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS start_time_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS duration_seconds DOUBLE PRECISION NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS sign_in_family_id TEXT,
    ADD COLUMN IF NOT EXISTS api_key_id BIGINT;

CREATE TABLE IF NOT EXISTS public.abs_hidden_continue_series (
    user_id    INTEGER NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    profile_id TEXT NOT NULL,
    series_id  TEXT NOT NULL,
    hidden_at  TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, series_id)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.abs_hidden_continue_series;
ALTER TABLE public.abs_playback_sessions
    DROP COLUMN IF EXISTS api_key_id,
    DROP COLUMN IF EXISTS sign_in_family_id,
    DROP COLUMN IF EXISTS duration_seconds,
    DROP COLUMN IF EXISTS start_time_seconds,
    DROP COLUMN IF EXISTS play_method,
    DROP COLUMN IF EXISTS media_player,
    DROP COLUMN IF EXISTS device_info,
    DROP COLUMN IF EXISTS library_id;
-- +goose StatementEnd
