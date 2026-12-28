-- +goose Up
-- A collection can follow a group of a live source (contract amendment 19):
-- its channels are that source's switched-on, present channels whose group
-- is the one it follows, as they are at every read, and none of them are
-- stored for it in tv_collection_channels. follow_group is the group's text
-- as the source stores it (tv_channels.source_group). There is no foreign key
-- to tv_sources: a collection whose source is deleted keeps what it followed
-- and is reported so, never quietly made an ordinary collection. A following
-- collection is in number or name order, never manual: its channels have no
-- positions of their own.
ALTER TABLE public.tv_collections
    ADD COLUMN IF NOT EXISTS follow_source_id text,
    ADD COLUMN IF NOT EXISTS follow_group text;

ALTER TABLE public.tv_collections
    DROP CONSTRAINT IF EXISTS tv_collections_follow_check,
    ADD CONSTRAINT tv_collections_follow_check CHECK (
        (follow_source_id IS NULL AND follow_group IS NULL)
        OR (follow_source_id <> '' AND follow_group <> '')),
    DROP CONSTRAINT IF EXISTS tv_collections_follow_order_check,
    ADD CONSTRAINT tv_collections_follow_order_check CHECK (follow_source_id IS NULL OR channel_order <> 'manual');

-- tv_collection_members is every collection's channels: those stored for an
-- ordinary collection, at their positions, and a following collection's, all
-- at position 0 (they are put in number or name order where they are read;
-- a constant keeps a filter on channel_id or collection_id pushed into both
-- halves). Every read of what a collection holds reads this view; writes go
-- to tv_collection_channels. The (source_id, source_group COLLATE "C", id)
-- index of tv_channels serves a following collection's channels: the group
-- is compared in that collation, as every read of a group compares it, or the
-- index does not apply and a large source is scanned whole. A group's text is
-- the same in either collation, so the comparison answers the same.
CREATE OR REPLACE VIEW public.tv_collection_members AS
    SELECT collection_id, channel_id, position FROM public.tv_collection_channels
    UNION ALL
    SELECT c.id, ch.id, 0
    FROM public.tv_collections c
    JOIN public.tv_channels ch
        ON ch.source_id = c.follow_source_id AND ch.source_group COLLATE "C" = c.follow_group COLLATE "C"
    WHERE c.follow_source_id IS NOT NULL AND ch.enabled AND ch.present;

-- +goose Down
DROP VIEW IF EXISTS public.tv_collection_members;
ALTER TABLE public.tv_collections
    DROP CONSTRAINT IF EXISTS tv_collections_follow_order_check,
    DROP CONSTRAINT IF EXISTS tv_collections_follow_check,
    DROP COLUMN IF EXISTS follow_group,
    DROP COLUMN IF EXISTS follow_source_id;
