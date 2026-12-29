-- +goose Up
-- What each library's local sidecar files offered a title for each artwork slot
-- when a write last read them: one row per item, season or episode and library.
-- A title held by several libraries picks each slot's art from every member's
-- row, so the result does not depend on which library was scanned first, and a
-- library that cannot read another's files never replaces or clears its art.
-- content_id leads the key because silo_rename_content_ids moves these rows
-- with the title when its content ID changes.
CREATE TABLE local_artwork_observations (
    content_id      TEXT COLLATE "C" NOT NULL,
    target_type     TEXT NOT NULL CHECK (target_type IN ('item', 'season', 'episode')),
    -- The item the row belongs to: itself, or a season's or episode's series.
    -- Deleting the item drops its rows.
    item_id         TEXT COLLATE "C" NOT NULL REFERENCES media_items(content_id) ON DELETE CASCADE ON UPDATE CASCADE,
    -- No foreign key to media_folders, on purpose. A deleted library's row
    -- stays behind as evidence that the library left the title, and a scan of a
    -- remaining library that finds it reconciles the title's art and deletes
    -- it. A cascade would delete the evidence with the library. Folder IDs come
    -- from a sequence and are never reused, so a stale row cannot name another
    -- library.
    media_folder_id INTEGER NOT NULL,
    -- Per slot, the library's best candidate {"source", "tier", "origin"}; the
    -- backdrop slot holds the ordered list. A slot the library read cleanly and
    -- found empty is JSON null; a slot it never read cleanly is absent.
    candidates      JSONB NOT NULL CHECK (jsonb_typeof(candidates) = 'object'),
    PRIMARY KEY (content_id, target_type, media_folder_id)
);

CREATE INDEX idx_local_artwork_observations_item ON local_artwork_observations (item_id);
CREATE INDEX idx_local_artwork_observations_folder ON local_artwork_observations (media_folder_id);

-- +goose Down
DROP TABLE local_artwork_observations;
