-- +goose NO TRANSACTION

-- +goose Up
-- Build new indexes on live user_personal_collections and abs_rss_feeds tables
-- concurrently so deployments do not block writes, and drop any invalid index
-- left by an interrupted build outside a transaction before recreating it.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_personal_collections_abs_manual;
CREATE INDEX CONCURRENTLY idx_user_personal_collections_abs_manual
    ON public.user_personal_collections (created_at, id)
 WHERE collection_type = 'manual' AND NOT native;

DROP INDEX CONCURRENTLY IF EXISTS public.abs_rss_feeds_entity_idx;
CREATE INDEX CONCURRENTLY abs_rss_feeds_entity_idx
    ON public.abs_rss_feeds (entity_type, entity_id);

DROP INDEX CONCURRENTLY IF EXISTS public.abs_rss_feeds_collection_idx;
CREATE INDEX CONCURRENTLY abs_rss_feeds_collection_idx
    ON public.abs_rss_feeds (collection_user_id, collection_id)
 WHERE collection_id IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.abs_rss_feeds_collection_idx;
DROP INDEX CONCURRENTLY IF EXISTS public.abs_rss_feeds_entity_idx;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_personal_collections_abs_manual;
