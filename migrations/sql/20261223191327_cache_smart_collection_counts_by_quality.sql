-- A smart server collection's item_count_cached counts its members for a
-- viewer without limits. A viewer whose playback-quality ceiling hides some of
-- its movies needs a smaller number, and running every collection's rules for
-- each such request took seconds on a large catalog. catalog.SmartCountRefresher
-- keeps their counts here when it recounts the collection.
--
-- A row belongs to one library_collections.smart_rule_generation and to the
-- item_count_cached counted with it, total. Readers ignore a row that does not
-- match both and count live, so a collection edited or recounted by a server
-- that does not know this table is not read from an older count.
-- It is a table of its own because writing library_collections would advance the
-- collection's revision.

-- +goose Up
CREATE TABLE public.library_collection_quality_counts (
    collection_id text NOT NULL,
    rule_generation bigint NOT NULL,
    total integer NOT NULL,
    within_1080p integer, -- NULL while no viewer has that ceiling
    within_2160p integer,
    CONSTRAINT library_collection_quality_counts_pkey PRIMARY KEY (collection_id),
    CONSTRAINT library_collection_quality_counts_collection_fkey FOREIGN KEY (collection_id)
        REFERENCES public.library_collections(id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE IF EXISTS public.library_collection_quality_counts;
