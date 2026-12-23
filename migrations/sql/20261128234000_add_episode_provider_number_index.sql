-- +goose NO TRANSACTION
-- +goose Up
-- Watch history reconciliation looks episodes up by the numbers their
-- provider gives them in its default order (episodes.provider_season_number,
-- provider_episode_number).
--
-- CONCURRENTLY avoids blocking episode writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. The index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_provider_numbers;
CREATE INDEX CONCURRENTLY idx_episodes_series_provider_numbers
ON public.episodes (series_id, provider_season_number, provider_episode_number)
WHERE provider_season_number IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_provider_numbers;
