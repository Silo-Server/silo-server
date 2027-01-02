-- +goose Up
-- A path has one row, owned by the last library to scan it. When library
-- folders overlap, this keeps the other libraries that scanned the same file,
-- so their viewers can still play it. Empty for every other file.
-- Deleting a library removes its ID from here.
ALTER TABLE media_files ADD COLUMN shared_library_ids integer[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE media_files DROP COLUMN shared_library_ids;
