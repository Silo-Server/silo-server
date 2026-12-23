-- +goose Up
-- A smart server collection's item_count_cached counts its members for a
-- viewer without limits. A viewer whose playback-quality ceiling hides some of
-- its movies needs a smaller number, and running every collection's rules for
-- each such request took seconds on a large catalog. catalog.SmartCountRefresher
-- keeps their count here, for each ceiling in use, when it recounts the
-- collection. A row counts only beside the item_count_cached it was counted
-- with, total. It is a table of its own because writing library_collections
-- would advance the collection's revision.
CREATE TABLE public.library_collection_quality_counts (
    collection_id text NOT NULL REFERENCES public.library_collections(id) ON DELETE CASCADE,
    quality text NOT NULL,
    total integer NOT NULL,
    playable integer NOT NULL,
    PRIMARY KEY (collection_id, quality)
);

-- +goose Down
DROP TABLE public.library_collection_quality_counts;
