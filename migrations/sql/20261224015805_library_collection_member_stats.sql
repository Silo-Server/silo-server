-- +goose Up
-- A collections list counts its members by collection ID, and PostgreSQL picks
-- the plan from how many members it expects those collections to hold. The
-- default target keeps the sizes of only the 100 largest collections and gives
-- every other one their average, so a library of small collections looks large
-- when another library holds large ones. This target keeps up to 1000 sizes.
ALTER TABLE public.library_collection_items ALTER COLUMN collection_id SET STATISTICS 1000;

-- The target takes effect at the next sample.
ANALYZE public.library_collection_items;

-- +goose Down
ALTER TABLE public.library_collection_items ALTER COLUMN collection_id SET STATISTICS -1;
