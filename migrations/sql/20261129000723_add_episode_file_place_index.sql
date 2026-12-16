-- +goose NO TRANSACTION
-- +goose Up
-- Multi-episode files span episodes by the numbers their files are named
-- with: an episode's file numbers, else its own (catalog.EpisodeFileSeasonSQL,
-- EpisodeFileEpisodeSQL). The span joins range over those per series, which
-- the (series_id, season_number, episode_number) key cannot serve.
--
-- CONCURRENTLY avoids blocking episode writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. The index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_file_place;
CREATE INDEX CONCURRENTLY idx_episodes_series_file_place
ON public.episodes (series_id, (COALESCE(file_season_number, season_number)), (COALESCE(file_episode_number, episode_number)));

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_file_place;
