-- +goose Up
-- One library type, books, replaces audiobooks and ebooks. book_formats says
-- which editions the library holds; it is only read while type is 'books'.
ALTER TABLE public.media_folders
    ADD COLUMN book_formats text[] NOT NULL DEFAULT '{audiobook,ebook}'
        CONSTRAINT media_folders_book_formats_check
        CHECK (cardinality(book_formats) > 0 AND book_formats <@ ARRAY['audiobook', 'ebook']);

-- The type was free text, so convert every spelling the server accepted: any
-- case, singular or plural, with surrounding white space as Go's
-- strings.TrimSpace defines it, and the two letters only Go lowercases to i
-- and k. Each library keeps the one format it had.
-- A library could also be called books already, a name that meant nothing, so
-- it was scanned for videos. One that holds anything gets another name without
-- a meaning: a book scan would mark its files missing. An empty one becomes a
-- books library.
UPDATE public.media_folders f
SET type = CASE WHEN n.kind = 'books' AND (
            EXISTS (SELECT 1 FROM public.media_files mf WHERE mf.media_folder_id = f.id)
            OR EXISTS (SELECT 1 FROM public.media_item_libraries mil WHERE mil.media_folder_id = f.id)
        ) THEN 'books-video' ELSE 'books' END,
    book_formats = CASE
        WHEN n.kind IN ('audiobook', 'audiobooks') THEN '{audiobook}'::text[]
        WHEN n.kind IN ('ebook', 'ebooks') THEN '{ebook}'::text[]
        ELSE '{audiobook,ebook}'::text[] END
FROM (
    SELECT id, lower(translate(btrim(type, E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'), E'\u0130\u212a', 'ik') COLLATE "C") AS kind
    FROM public.media_folders
) n
WHERE f.id = n.id
  AND n.kind IN ('audiobook', 'audiobooks', 'ebook', 'ebooks', 'books');

-- Library memberships of books whose format is switched off. Catalog lists
-- read media_item_libraries, so moving a row here hides the book, and moving
-- it back shows it again with the date it was added. Files, progress and the
-- item itself do not change.
CREATE TABLE public.book_format_hidden_items (
    content_id      text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    media_folder_id integer NOT NULL
        REFERENCES public.media_folders(id) ON DELETE CASCADE,
    first_seen_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (content_id, media_folder_id)
);
CREATE INDEX idx_book_format_hidden_items_folder ON public.book_format_hidden_items (media_folder_id);

-- A scan that was running when the format was switched off, and any other
-- writer, still inserts memberships. Divert them, so no path can show a book
-- the setting hides. FOR KEY SHARE is the lock the foreign key takes anyway:
-- it waits for a change of formats in progress and then reads the new ones.
-- The formats are tested after the lock, since a test in the query would skip
-- the wait whenever the old formats still allow the book.
-- BEFORE triggers run in name order, so this one runs ahead of
-- media_item_libraries_restore_first_seen.
-- +goose StatementBegin
CREATE FUNCTION public.hide_disabled_book_format()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    formats text[];
BEGIN
    SELECT f.book_formats INTO formats
    FROM public.media_folders f
    WHERE f.id = NEW.media_folder_id AND f.type = 'books'
    FOR KEY SHARE;
    IF NOT FOUND OR cardinality(formats) > 1 OR NOT EXISTS (
        SELECT 1 FROM public.media_items mi
        WHERE mi.content_id = NEW.content_id
          AND mi.type IN ('audiobook', 'ebook')
          AND mi.type <> ALL (formats)
    ) THEN
        RETURN NEW;
    END IF;
    INSERT INTO public.book_format_hidden_items (content_id, media_folder_id, first_seen_at)
    VALUES (NEW.content_id, NEW.media_folder_id, NEW.first_seen_at)
    ON CONFLICT (content_id, media_folder_id) DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER media_item_libraries_hide_disabled_book_format
BEFORE INSERT ON public.media_item_libraries
FOR EACH ROW
EXECUTE FUNCTION public.hide_disabled_book_format();

-- +goose Down
DROP TRIGGER media_item_libraries_hide_disabled_book_format ON public.media_item_libraries;
DROP FUNCTION public.hide_disabled_book_format();
INSERT INTO public.media_item_libraries (content_id, media_folder_id, first_seen_at)
SELECT content_id, media_folder_id, first_seen_at FROM public.book_format_hidden_items
ON CONFLICT (content_id, media_folder_id) DO NOTHING;
DROP TABLE public.book_format_hidden_items;
-- The old types hold one format each. A library with both becomes an
-- audiobook library, whose next scan marks its ebook files missing.
UPDATE public.media_folders
SET type = CASE WHEN 'audiobook' = ANY (book_formats) THEN 'audiobooks' ELSE 'ebooks' END
WHERE type = 'books';
ALTER TABLE public.media_folders DROP COLUMN book_formats;
