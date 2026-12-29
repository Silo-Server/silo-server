-- +goose NO TRANSACTION
-- +goose Up
-- Returning Shows starts from the releases inside its lookback window.
-- Silent imports and specials can never be a returning season. Keep them
-- out of the index, and carry the library and series for the scoped read.
-- Drop first so a retry can replace an interrupted concurrent build.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_availability_recent_release;
CREATE INDEX CONCURRENTLY idx_episode_availability_recent_release
    ON public.episode_availability (released_at) INCLUDE (library_id, series_id)
    WHERE released_at IS NOT NULL AND season_number > 0;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_availability_recent_release;
