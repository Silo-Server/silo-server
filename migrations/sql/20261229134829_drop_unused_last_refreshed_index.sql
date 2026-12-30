-- +goose NO TRANSACTION

-- +goose Up
-- No query can use this index: each one that reads last_refreshed also takes
-- titles without it, which the index leaves out. But every refresh changes
-- last_refreshed, so PostgreSQL could not update the row in place and added an
-- entry to each index of media_items.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_last_refreshed;

-- +goose Down
-- A canceled build can leave an invalid index with this name.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_last_refreshed;
CREATE INDEX CONCURRENTLY idx_media_items_last_refreshed
    ON public.media_items (last_refreshed NULLS FIRST) WHERE last_refreshed IS NOT NULL;
