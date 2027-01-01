-- +goose NO TRANSACTION
-- +goose Up
-- A live source has no bound on its channels, so the admin reads of one
-- source's channels are paged by id (ListSourceChannelPage) and filtered by
-- group (the group filter, the groups list, the switch by group). Without
-- these, each page and each group read scans every channel of every source.
--
-- CONCURRENTLY avoids blocking channel writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. Each index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_tv_channels_source_id;
CREATE INDEX CONCURRENTLY idx_tv_channels_source_id
ON public.tv_channels (source_id, id);
DROP INDEX CONCURRENTLY IF EXISTS public.idx_tv_channels_source_group;
CREATE INDEX CONCURRENTLY idx_tv_channels_source_group
ON public.tv_channels (source_id, source_group COLLATE "C", id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_tv_channels_source_group;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_tv_channels_source_id;
