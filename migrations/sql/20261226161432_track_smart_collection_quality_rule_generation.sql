-- +goose Up
-- Leave counts from older servers unversioned. The reader counts those
-- collections live until a refresh records which rule it counted.
ALTER TABLE public.library_collection_quality_counts ADD COLUMN rule_generation bigint;

-- +goose Down
ALTER TABLE public.library_collection_quality_counts DROP COLUMN rule_generation;
