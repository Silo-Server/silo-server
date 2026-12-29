-- +goose Up
-- +goose StatementBegin
-- An admin's chapter list for an audiobook, on the whole book's timeline
-- (seconds from the start of its first part), as Audiobookshelf's chapter
-- editor saves it. It replaces the chapters read from the files wherever a
-- book's chapters are shown, and no scan writes it, so it survives rescans
-- like a field lock. Removing the book removes its chapters.
CREATE TABLE audiobook_chapter_overrides (
    content_id TEXT COLLATE "C" PRIMARY KEY REFERENCES media_items(content_id) ON DELETE CASCADE ON UPDATE CASCADE,
    chapters   JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS audiobook_chapter_overrides;
-- +goose StatementEnd
