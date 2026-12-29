-- +goose NO TRANSACTION
-- +goose Up
-- A progress page without a status spans both partial indexes and also
-- includes cleared resume points. The page first seeks by timestamp, then
-- orders ties by ID within the page. Keep the smaller profile-only index
-- for full-profile reads and counts.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_uwp_profile_updated_at;
CREATE INDEX CONCURRENTLY idx_uwp_profile_updated_at
    ON public.user_watch_progress (user_id, profile_id, updated_at DESC);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_uwp_profile_updated_at;
