-- +goose NO TRANSACTION
-- +goose Up
-- The channels a refresh removes (sourcestore.dueForRemoval): a source's
-- absent ones, by the removal clock they went absent at (none: before
-- there was one, so 0), then id. A removal batch reads them off this index
-- in its order, so it reads about as many rows as it removes.
--
-- CONCURRENTLY avoids blocking channel writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. The index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.tv_channels_absent_idx;
CREATE INDEX CONCURRENTLY tv_channels_absent_idx
ON public.tv_channels (source_id, (COALESCE(absent_clock, 0)), id) WHERE NOT present;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.tv_channels_absent_idx;
