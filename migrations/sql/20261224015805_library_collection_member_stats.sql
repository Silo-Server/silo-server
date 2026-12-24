-- +goose Up
-- A collections list counts its members by collection ID, and PostgreSQL picks
-- the plan from how many members it expects those collections to hold. By
-- default it records the sizes of at most 100 collections and gives each of the
-- others an equal share of the remaining members, so a library of small
-- collections looks large when another library holds many large ones. This
-- target lets it record up to 1000 sizes.
ALTER TABLE public.library_collection_items ALTER COLUMN collection_id SET STATISTICS 1000;

-- The target takes effect at the next sample.
ANALYZE public.library_collection_items;

-- +goose Down
ALTER TABLE public.library_collection_items ALTER COLUMN collection_id SET STATISTICS -1;
