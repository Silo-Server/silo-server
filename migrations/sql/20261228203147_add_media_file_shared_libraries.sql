-- +goose Up
-- A path has one row, owned by the last library to scan it. When library
-- folders overlap, this keeps the other libraries that scanned the same file,
-- so their viewers can still play it. Empty for every other file. A deleted
-- library's ID can stay behind; IDs are never reused, so it matches nothing.
ALTER TABLE media_files ADD COLUMN shared_library_ids integer[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE media_files DROP COLUMN shared_library_ids;
