-- +goose Up
-- A collection holds channels of its own (tv_collection_channels) and any
-- number of source groups it keeps in sync, less the channels left out of
-- those groups. A collection that followed one group becomes one with that
-- group. source_id has no foreign key: a group whose source is deleted is
-- kept and reported so.
CREATE TABLE public.tv_collection_groups (
    collection_id text NOT NULL REFERENCES public.tv_collections (id) ON DELETE CASCADE,
    source_id text NOT NULL,
    -- The group's text as the source stores it (tv_channels.source_group).
    source_group text NOT NULL,
    position integer NOT NULL,
    PRIMARY KEY (collection_id, source_id, source_group),
    CONSTRAINT tv_collection_groups_named_check CHECK (source_id <> '' AND source_group <> '')
);
CREATE INDEX tv_collection_groups_group_idx ON public.tv_collection_groups (source_id, source_group COLLATE "C");

CREATE TABLE public.tv_collection_left_out (
    collection_id text NOT NULL REFERENCES public.tv_collections (id) ON DELETE CASCADE,
    channel_id text NOT NULL REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    PRIMARY KEY (collection_id, channel_id)
);
CREATE INDEX tv_collection_left_out_channel_idx ON public.tv_collection_left_out (channel_id);

INSERT INTO public.tv_collection_groups (collection_id, source_id, source_group, position)
SELECT id, follow_source_id, follow_group, 0 FROM public.tv_collections WHERE follow_source_id IS NOT NULL;

-- Every read of what a collection holds reads this view, access included.
-- A channel is in it once: as the collection's own when it is that, else
-- from its group, after every channel of its own. A channel has one source
-- and one group, so no two groups give the same one.
CREATE OR REPLACE VIEW public.tv_collection_members AS
    SELECT collection_id, channel_id, position FROM public.tv_collection_channels
    UNION ALL
    SELECT g.collection_id, ch.id, 2147483647
    FROM public.tv_collection_groups g
    JOIN public.tv_channels ch
        ON ch.source_id = g.source_id AND ch.source_group COLLATE "C" = g.source_group COLLATE "C"
    WHERE ch.enabled AND ch.present
      AND NOT EXISTS (SELECT 1 FROM public.tv_collection_channels o
        WHERE o.collection_id = g.collection_id AND o.channel_id = ch.id)
      AND NOT EXISTS (SELECT 1 FROM public.tv_collection_left_out x
        WHERE x.collection_id = g.collection_id AND x.channel_id = ch.id);

ALTER TABLE public.tv_collections
    DROP CONSTRAINT IF EXISTS tv_collections_follow_order_check,
    DROP CONSTRAINT IF EXISTS tv_collections_follow_check,
    DROP COLUMN follow_group,
    DROP COLUMN follow_source_id;

-- +goose Down
-- The older server follows one group and nothing else. A collection that is
-- that keeps following it; any other keeps the channels it holds now, as its
-- own, and no longer follows its groups.
ALTER TABLE public.tv_collections
    ADD COLUMN follow_source_id text,
    ADD COLUMN follow_group text;
UPDATE public.tv_collections c
SET follow_source_id = g.source_id, follow_group = g.source_group,
    channel_order = CASE c.channel_order WHEN 'manual' THEN 'number' ELSE c.channel_order END
FROM public.tv_collection_groups g
WHERE g.collection_id = c.id
  AND (SELECT count(*) FROM public.tv_collection_groups o WHERE o.collection_id = c.id) = 1
  AND NOT EXISTS (SELECT 1 FROM public.tv_collection_channels o WHERE o.collection_id = c.id)
  AND NOT EXISTS (SELECT 1 FROM public.tv_collection_left_out o WHERE o.collection_id = c.id);
INSERT INTO public.tv_collection_channels (collection_id, channel_id, position)
SELECT m.collection_id, m.channel_id,
    COALESCE((SELECT max(o.position) + 1 FROM public.tv_collection_channels o WHERE o.collection_id = m.collection_id), 0)
        + (row_number() OVER (PARTITION BY m.collection_id ORDER BY m.channel_id))::int - 1
FROM public.tv_collection_members m
JOIN public.tv_collections c ON c.id = m.collection_id AND c.follow_source_id IS NULL
WHERE NOT EXISTS (SELECT 1 FROM public.tv_collection_channels o WHERE o.collection_id = m.collection_id AND o.channel_id = m.channel_id);
ALTER TABLE public.tv_collections
    ADD CONSTRAINT tv_collections_follow_check CHECK (
        (follow_source_id IS NULL AND follow_group IS NULL)
        OR (follow_source_id <> '' AND follow_group <> '')),
    ADD CONSTRAINT tv_collections_follow_order_check CHECK (follow_source_id IS NULL OR channel_order <> 'manual');
CREATE OR REPLACE VIEW public.tv_collection_members AS
    SELECT collection_id, channel_id, position FROM public.tv_collection_channels
    UNION ALL
    SELECT c.id, ch.id, 0
    FROM public.tv_collections c
    JOIN public.tv_channels ch
        ON ch.source_id = c.follow_source_id AND ch.source_group COLLATE "C" = c.follow_group COLLATE "C"
    WHERE c.follow_source_id IS NOT NULL AND ch.enabled AND ch.present;
DROP TABLE public.tv_collection_left_out;
DROP TABLE public.tv_collection_groups;
