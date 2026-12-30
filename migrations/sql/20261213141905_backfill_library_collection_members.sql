-- +goose NO TRANSACTION
-- +goose Up
-- The old primary key supplies the seek order. The trigger fills in new
-- rows and updates behind the cursor, including changes to either key.
-- +goose StatementBegin
CREATE OR REPLACE PROCEDURE public.backfill_library_collection_members()
LANGUAGE plpgsql AS $$
DECLARE
    cursor_collection text;
    cursor_item text;
BEGIN
    SELECT collection_id, media_item_id INTO cursor_collection, cursor_item
    FROM public.library_collection_items WHERE member_id IS NULL
    ORDER BY collection_id, media_item_id LIMIT 1;
    WHILE cursor_collection IS NOT NULL LOOP
        -- A merge can hold a collection's revision row and want a member this
        -- batch holds. Give way before PostgreSQL sees a deadlock, then retry.
        BEGIN
            PERFORM set_config('lock_timeout', '200ms', true);
            WITH batch AS (
                SELECT collection_id, media_item_id
                FROM public.library_collection_items
                WHERE (collection_id, media_item_id) >= (cursor_collection, cursor_item)
                  AND member_id IS NULL
                ORDER BY collection_id, media_item_id LIMIT 1000 FOR UPDATE
            ), filled AS (
                UPDATE public.library_collection_items AS i SET member_id = i.media_item_id
                FROM batch b
                WHERE i.collection_id = b.collection_id AND i.media_item_id = b.media_item_id
                RETURNING i.collection_id, i.media_item_id
            )
            SELECT collection_id, media_item_id INTO cursor_collection, cursor_item
            FROM filled ORDER BY collection_id DESC, media_item_id DESC LIMIT 1;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            PERFORM pg_sleep(0.1);
        END;
        COMMIT;
    END LOOP;
END;
$$;
-- +goose StatementEnd
CALL public.backfill_library_collection_members();
DROP PROCEDURE public.backfill_library_collection_members();

ALTER TABLE public.library_collection_items
    VALIDATE CONSTRAINT library_collection_items_episode_id_fkey,
    VALIDATE CONSTRAINT library_collection_items_season_id_fkey,
    VALIDATE CONSTRAINT library_collection_items_one_member,
    VALIDATE CONSTRAINT library_collection_items_member_id_nn;

-- Keep the title indexes for old replicas. Their ON CONFLICT target needs
-- its own unique index before the title primary key can be retired.
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_media_item_key;
CREATE UNIQUE INDEX CONCURRENTLY library_collection_items_media_item_key
    ON public.library_collection_items (collection_id, media_item_id);
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_member_order;
CREATE INDEX CONCURRENTLY idx_library_collection_items_member_order
    ON public.library_collection_items (collection_id, position, source_rank, member_id);
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_member_continuation_idx;
CREATE INDEX CONCURRENTLY library_collection_items_member_continuation_idx
    ON public.library_collection_items (collection_id, COALESCE(position, 0), member_id);
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_episode_id;
CREATE INDEX CONCURRENTLY idx_library_collection_items_episode_id
    ON public.library_collection_items (episode_id) WHERE episode_id IS NOT NULL;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_season_id;
CREATE INDEX CONCURRENTLY idx_library_collection_items_season_id
    ON public.library_collection_items (season_id) WHERE season_id IS NOT NULL;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_non_title;
CREATE INDEX CONCURRENTLY idx_library_collection_items_non_title
    ON public.library_collection_items (collection_id) WHERE media_item_id IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_non_title;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_season_id;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_episode_id;
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_member_continuation_idx;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_library_collection_items_member_order;
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_media_item_key;
