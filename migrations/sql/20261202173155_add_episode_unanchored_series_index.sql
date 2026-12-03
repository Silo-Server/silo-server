-- +goose NO TRANSACTION
-- +goose Up
-- The active dropped-series read (catalog.droppedSeriesStateQuery) finds a
-- dropped series' progress by the key range its episode IDs share
-- (episode-<provider>-<id>-…). An episode whose ID lacks its series' anchor
-- (a generated ID, or one kept from before the series matched) falls outside
-- that range, so the read looks those episodes up per dropped series. This
-- index holds only them, which keeps that lookup to one probe per drop
-- instead of a pass over every episode of the series, and carries their
-- content IDs, so the lookup reads the index alone. The predicate is the
-- query's own expression, which the planner needs to match it; change both
-- together.
--
-- CONCURRENTLY avoids blocking episode writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. The index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored;
CREATE INDEX CONCURRENTLY idx_episodes_series_unanchored
ON public.episodes (series_id) INCLUDE (content_id)
WHERE NOT starts_with(content_id, 'episode-' || substr(series_id, 8) || '-');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_series_unanchored;
