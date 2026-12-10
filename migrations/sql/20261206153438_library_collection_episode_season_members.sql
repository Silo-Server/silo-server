-- +goose Up
-- A synced library collection can hold episodes and seasons as well as titles
-- (an MDBList list of episodes). Each kind of member gets its own column with
-- its own foreign key, so a delete of the episode, season, or title removes
-- the member through the cascade, and an episode's or season's content-ID
-- rekey moves it. A title's foreign key cascades deletes only.
-- Exactly one of the three is set, and member_id is the one that is.
--
-- Existing rows are titles: media_item_id stays set and member_id equals it,
-- so nothing is backfilled. Adding the stored generated column rewrites the
-- table under its ACCESS EXCLUSIVE lock; it holds one row per member, small
-- next to the catalog tables.
ALTER TABLE public.library_collection_items
    DROP CONSTRAINT library_collection_items_pkey,
    ALTER COLUMN media_item_id DROP NOT NULL,
    ADD COLUMN episode_id text COLLATE "C"
        REFERENCES public.episodes (content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    ADD COLUMN season_id text COLLATE "C"
        REFERENCES public.seasons (content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    ADD COLUMN member_id text COLLATE "C"
        GENERATED ALWAYS AS (COALESCE(media_item_id, episode_id, season_id)) STORED,
    ADD CONSTRAINT library_collection_items_one_member
        CHECK (num_nonnulls(media_item_id, episode_id, season_id) = 1);

ALTER TABLE public.library_collection_items
    ADD CONSTRAINT library_collection_items_pkey PRIMARY KEY (collection_id, member_id);
-- Servers of the previous release write titles with
-- ON CONFLICT (collection_id, media_item_id), which needs a unique index on
-- exactly those columns. Keeping one lets them share this schema during a
-- rolling upgrade. Episode and season members leave media_item_id NULL, and
-- NULLs are distinct, so they never collide here.
CREATE UNIQUE INDEX library_collection_items_media_item_key
    ON public.library_collection_items (collection_id, media_item_id);
-- The same servers replace a collection's members by deleting every row whose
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

DROP INDEX public.idx_library_collection_items_order;
CREATE INDEX idx_library_collection_items_order
    ON public.library_collection_items (collection_id, position, source_rank, member_id);
DROP INDEX public.library_collection_items_continuation_idx;
CREATE INDEX library_collection_items_continuation_idx
    ON public.library_collection_items (collection_id, COALESCE(position, 0), member_id);
-- The cascades from episodes and seasons look members up by these.
CREATE INDEX idx_library_collection_items_episode_id
    ON public.library_collection_items (episode_id) WHERE episode_id IS NOT NULL;
CREATE INDEX idx_library_collection_items_season_id
    ON public.library_collection_items (season_id) WHERE season_id IS NOT NULL;
-- Readers look for a collection's episode and season members by this, which
-- for a collection of titles finds nothing without reading its rows.
CREATE INDEX idx_library_collection_items_non_title
    ON public.library_collection_items (collection_id) WHERE media_item_id IS NULL;

-- +goose Down
DROP TRIGGER library_collection_items_guard_member_delete ON public.library_collection_items;
DROP FUNCTION public.library_collection_items_guard_member_delete();
DELETE FROM public.library_collection_items WHERE media_item_id IS NULL;
DROP INDEX public.library_collection_items_media_item_key;
DROP INDEX public.idx_library_collection_items_non_title;
DROP INDEX public.idx_library_collection_items_season_id;
DROP INDEX public.idx_library_collection_items_episode_id;
DROP INDEX public.library_collection_items_continuation_idx;
CREATE INDEX library_collection_items_continuation_idx
    ON public.library_collection_items (collection_id, COALESCE(position, 0), media_item_id);
DROP INDEX public.idx_library_collection_items_order;
CREATE INDEX idx_library_collection_items_order
    ON public.library_collection_items (collection_id, position, source_rank, media_item_id);
ALTER TABLE public.library_collection_items
    DROP CONSTRAINT library_collection_items_pkey,
    DROP CONSTRAINT library_collection_items_one_member,
    DROP COLUMN member_id,
    DROP COLUMN season_id,
    DROP COLUMN episode_id,
    ALTER COLUMN media_item_id SET NOT NULL,
    ADD CONSTRAINT library_collection_items_pkey PRIMARY KEY (collection_id, media_item_id);
