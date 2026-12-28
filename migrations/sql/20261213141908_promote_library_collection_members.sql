-- +goose NO TRANSACTION
-- +goose Up
-- Promotion renames the candidate to library_collection_items_pkey. A
-- retry can drop an unfinished candidate without dropping the live key.
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_member_candidate;
CREATE UNIQUE INDEX CONCURRENTLY library_collection_items_member_candidate
    ON public.library_collection_items (collection_id, member_id);

-- The validated IS NOT NULL check proves this without a table scan. The lock is
-- taken in short tries, as in 20261206153438, so collection reads don't queue
-- behind a long transaction that has read the table.
-- +goose StatementBegin
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '1 minute';
BEGIN
    LOOP
        BEGIN
            PERFORM set_config('lock_timeout', '2s', true);
            LOCK TABLE public.library_collection_items IN SHARE UPDATE EXCLUSIVE MODE;
            PERFORM set_config('lock_timeout', '60ms', true);
            LOCK TABLE public.library_collection_items IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
        END;
        PERFORM pg_sleep(0.1);
    END LOOP;
    ALTER TABLE public.library_collection_items ALTER COLUMN member_id SET NOT NULL;
    ALTER TABLE public.library_collection_items DROP CONSTRAINT library_collection_items_pkey;
    ALTER TABLE public.library_collection_items
        ADD CONSTRAINT library_collection_items_pkey PRIMARY KEY USING INDEX library_collection_items_member_candidate,
        ALTER COLUMN media_item_id DROP NOT NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- A title-only schema cannot represent episode or season rows. Refuse to
-- discard them, and prevent new ones while preparing the old key.
-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE public.library_collection_items IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT FROM public.library_collection_items WHERE media_item_id IS NULL) THEN
        RAISE EXCEPTION 'Cannot downgrade collections containing episode or season members';
    END IF;
    ALTER TABLE public.library_collection_items
        DROP CONSTRAINT IF EXISTS library_collection_items_title_nn,
        ADD CONSTRAINT library_collection_items_title_nn CHECK (media_item_id IS NOT NULL) NOT VALID;
END;
$$;
-- +goose StatementEnd
ALTER TABLE public.library_collection_items VALIDATE CONSTRAINT library_collection_items_title_nn;
DROP INDEX CONCURRENTLY IF EXISTS public.library_collection_items_title_candidate;
CREATE UNIQUE INDEX CONCURRENTLY library_collection_items_title_candidate
    ON public.library_collection_items (collection_id, media_item_id);
-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE public.library_collection_items ALTER COLUMN media_item_id SET NOT NULL;
    ALTER TABLE public.library_collection_items DROP CONSTRAINT library_collection_items_pkey;
    ALTER TABLE public.library_collection_items
        ADD CONSTRAINT library_collection_items_pkey PRIMARY KEY USING INDEX library_collection_items_title_candidate,
        ALTER COLUMN member_id DROP NOT NULL,
        DROP CONSTRAINT library_collection_items_title_nn;
END;
$$;
-- +goose StatementEnd
