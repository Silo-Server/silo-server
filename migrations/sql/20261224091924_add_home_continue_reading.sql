-- +goose Up
-- Home has Continue Listening since there are audiobook libraries. A server that has
-- ebooks gets Continue Reading beside it: a book now shows in the row of the edition
-- its reader used last, which had no place on Home. A server whose Home was never
-- stored takes the row from its defaults.
-- +goose StatementBegin
WITH place AS (
    SELECT COALESCE(
        (SELECT MAX(position) FROM page_sections
         WHERE scope = 'home' AND library_id IS NULL AND section_type = 'continue_watching'),
        -1) + 1 AS position
    WHERE EXISTS (SELECT 1 FROM media_folders WHERE type = 'books' AND 'ebook' = ANY (book_formats))
      AND EXISTS (SELECT 1 FROM page_sections WHERE scope = 'home' AND library_id IS NULL)
      AND NOT EXISTS (
          SELECT 1 FROM page_sections
          WHERE scope = 'home' AND library_id IS NULL AND section_type = 'continue_watching'
            AND (config->>'continue_type' = 'reading' OR config->>'filter_type' = 'ebook' OR config->>'media_scope' = 'ebook'))
), shifted AS (
    UPDATE page_sections SET position = page_sections.position + 1, updated_at = now()
    FROM place
    WHERE scope = 'home' AND library_id IS NULL AND page_sections.position >= place.position
)
INSERT INTO page_sections (id, scope, library_id, position, section_type, title, featured, item_limit, config, enabled, title_key, created_at, updated_at)
SELECT gen_random_uuid()::text, 'home', NULL, position, 'continue_watching', 'Continue Reading', false, 20,
       '{"continue_type": "reading"}'::jsonb, true, 'home.section.continueReading', now(), now()
FROM place;
-- +goose StatementEnd

-- +goose Down
DELETE FROM page_sections
WHERE scope = 'home' AND library_id IS NULL AND section_type = 'continue_watching'
  AND title_key = 'home.section.continueReading' AND config->>'continue_type' = 'reading';
