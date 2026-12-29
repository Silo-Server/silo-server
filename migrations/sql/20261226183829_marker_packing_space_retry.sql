-- +goose Up
-- Keep the last retry time even after a successful retry. A node carrying
-- an older measurement may still be waiting to claim a batch.
ALTER TABLE marker_packing_cursor ADD COLUMN space_retry_at timestamptz;

-- Older archives could retain a pending checkpoint without its data.
DELETE FROM marker_packing_cursor
WHERE NOT EXISTS (SELECT FROM media_intro_fingerprints);

-- +goose Down
ALTER TABLE marker_packing_cursor DROP COLUMN space_retry_at;
