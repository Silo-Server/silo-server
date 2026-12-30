-- +goose Up
-- The collections the server made for a section that has been deleted since.
-- Only these are cleaned up. noted_at moves forward when a profile saves a row
-- naming the collection, so a cleanup that has not seen that row leaves it.
CREATE TABLE public.section_collection_leftovers (
    collection_id text PRIMARY KEY REFERENCES public.library_collections(id) ON DELETE CASCADE,
    noted_at timestamp with time zone NOT NULL DEFAULT clock_timestamp()
);

-- +goose Down
DROP TABLE public.section_collection_leftovers;
