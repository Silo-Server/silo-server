-- +goose Up
-- +goose StatementBegin
-- Audiobookshelf collections and playlists belong to one library, as in
-- Audiobookshelf, so the ABS-compatible API can list them per library and
-- report their real library ID. NULL marks a row written before this column
-- existed whose books name no audiobook library: the ABS API shows it in every
-- audiobook library its reader may see. Native personal collections never set
-- it.
ALTER TABLE user_personal_collections ADD COLUMN abs_library_id INTEGER;

-- Existing Audiobookshelf rows take the audiobook library their books are in
-- (the lowest one when they span several).
UPDATE user_personal_collections c
   SET abs_library_id = lib.media_folder_id
  FROM (
        SELECT i.user_id, i.collection_id, MIN(mil.media_folder_id) AS media_folder_id
          FROM user_personal_collection_items i
          JOIN media_item_libraries mil ON mil.content_id = i.media_item_id
          JOIN media_folders mf ON mf.id = mil.media_folder_id AND mf.type IN ('audiobooks', 'audiobook')
         GROUP BY i.user_id, i.collection_id
       ) lib
 WHERE c.user_id = lib.user_id
   AND c.id = lib.collection_id
   AND NOT c.native
   AND c.collection_type IN ('manual', 'playlist');

-- Audiobookshelf collections are listed server-wide in creation order.
CREATE INDEX idx_user_personal_collections_abs_manual
    ON user_personal_collections (created_at, id)
 WHERE collection_type = 'manual' AND NOT native;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_user_personal_collections_abs_manual;
ALTER TABLE user_personal_collections DROP COLUMN IF EXISTS abs_library_id;
-- +goose StatementEnd
