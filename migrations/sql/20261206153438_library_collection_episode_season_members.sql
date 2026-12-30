-- +goose Up
-- A running server's provider-ID merge writes episodes and seasons before
-- collection items, and the new foreign keys lock all three tables. Take every
-- lock up front in short tries that release them all on a miss, as
-- 20261104070617_content_id_references_c_collation does, so neither side
-- deadlocks and collection reads never queue for longer than one try. The
-- first locks block no reads or writes: they wait long enough for PostgreSQL to
-- cancel an autovacuum, which the short tries never do. After a minute the
-- migration fails, and the next start tries again.
-- +goose StatementBegin
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '1 minute';
BEGIN
    LOOP
        BEGIN
            PERFORM set_config('lock_timeout', '2s', true);
            LOCK TABLE public.seasons, public.episodes, public.library_collection_items IN SHARE UPDATE EXCLUSIVE MODE;
            PERFORM set_config('lock_timeout', '60ms', true);
            LOCK TABLE public.seasons, public.episodes IN SHARE ROW EXCLUSIVE MODE;
            LOCK TABLE public.library_collection_items IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
        END;
        PERFORM pg_sleep(0.1);
    END LOOP;
    PERFORM set_config('lock_timeout', '10s', true);
END;
$$;
-- +goose StatementEnd

-- Keep the title key in place while other replicas write through the
-- backfill. Nullable columns with no default avoid rewriting the heap.
ALTER TABLE public.library_collection_items
    ADD COLUMN episode_id text COLLATE "C",
    ADD COLUMN season_id text COLLATE "C",
    ADD COLUMN member_id text COLLATE "C",
    ADD CONSTRAINT library_collection_items_episode_id_fkey FOREIGN KEY (episode_id)
        REFERENCES public.episodes (content_id) ON UPDATE CASCADE ON DELETE CASCADE NOT VALID,
    ADD CONSTRAINT library_collection_items_season_id_fkey FOREIGN KEY (season_id)
        REFERENCES public.seasons (content_id) ON UPDATE CASCADE ON DELETE CASCADE NOT VALID,
    ADD CONSTRAINT library_collection_items_one_member
        CHECK (num_nonnulls(media_item_id, episode_id, season_id) = 1) NOT VALID,
    ADD CONSTRAINT library_collection_items_member_id_nn CHECK (member_id IS NOT NULL) NOT VALID;

-- Cover every update, including an old writer changing only the position
-- of a row the backfill hasn't reached, and cascaded episode/season rekeys.
-- +goose StatementBegin
CREATE FUNCTION public.library_collection_items_set_member_id() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    NEW.member_id := COALESCE(NEW.media_item_id, NEW.episode_id, NEW.season_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER library_collection_items_set_member_id
    BEFORE INSERT OR UPDATE ON public.library_collection_items
    FOR EACH ROW EXECUTE FUNCTION public.library_collection_items_set_member_id();

-- Older servers replace a collection's members by deleting every row whose
-- media_item_id their list leaves out, which an episode or season member never
-- matches, so syncing the list would empty the collection. This trigger
-- refuses a direct delete of an episode or season member unless the
-- transaction sets silo.collection_member_writes, as this release's writers
-- do; the older server's sync then fails and keeps the members. Deletes that
-- cascade from an episode, season or collection run nested inside another
-- trigger and go through.
-- +goose StatementBegin
CREATE FUNCTION public.library_collection_items_guard_member_delete() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF pg_trigger_depth() = 1
       AND current_setting('silo.collection_member_writes', true) IS DISTINCT FROM 'on' THEN
        RAISE EXCEPTION 'library collection % holds episode or season members, which only a newer Silo release can remove', OLD.collection_id
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER library_collection_items_guard_member_delete
    BEFORE DELETE ON public.library_collection_items
    FOR EACH ROW WHEN (OLD.media_item_id IS NULL)
    EXECUTE FUNCTION public.library_collection_items_guard_member_delete();

-- +goose Down
DROP TRIGGER library_collection_items_guard_member_delete ON public.library_collection_items;
DROP FUNCTION public.library_collection_items_guard_member_delete();
DROP TRIGGER library_collection_items_set_member_id ON public.library_collection_items;
DROP FUNCTION public.library_collection_items_set_member_id();
ALTER TABLE public.library_collection_items
    DROP COLUMN member_id,
    DROP COLUMN season_id,
    DROP COLUMN episode_id;
