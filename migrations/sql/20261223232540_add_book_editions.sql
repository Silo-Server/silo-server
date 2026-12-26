-- +goose Up
-- A book is one catalog item (media_items.type 'book', the work) with its
-- editions under it: the audiobook and ebook items, which keep their content
-- IDs, files and progress. See docs/architecture/book-works.md.

CREATE TABLE public.book_editions (
    edition_content_id text COLLATE "C" PRIMARY KEY
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    work_content_id text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    link_source text NOT NULL,
    confidence double precision NOT NULL DEFAULT 1,
    -- The place of the edition among those of its work (catalog.BestEditionOrder). The
    -- work has the text and cover of the first, 1. A viewer who may not see that one is
    -- shown the first that they may. The default keeps an edition last until the refresh
    -- of its work, in the transaction that links it, gives it a place.
    shown_order smallint NOT NULL DEFAULT 32767,
    -- When the edition came to this work. The earliest counts when they part.
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now(),
    CONSTRAINT book_editions_not_itself CHECK (edition_content_id <> work_content_id),
    CONSTRAINT book_editions_link_source_check CHECK (link_source IN
        ('manual', 'work_id', 'edition_id', 'folder', 'series', 'title_author', 'single')),
    CONSTRAINT book_editions_confidence_check CHECK (confidence >= 0 AND confidence <= 1)
);

CREATE INDEX idx_book_editions_work ON public.book_editions (work_content_id, shown_order, edition_content_id);

-- The few works with fields that an admin wrote. A query for a viewer with limits tests
-- those fields on the work, and all others on the edition that the viewer is shown.
CREATE INDEX idx_media_items_locked_books ON public.media_items (content_id)
    WHERE type = 'book' AND locked_fields <> '{}';

-- What a work holds besides its media_items row. chosen_edition_id is an
-- admin's choice of the edition the work's text and cover come from, and
-- source_edition_id the edition they come from now. source_edition_id is NULL
-- while the work waits for a refresh: one of its editions was deleted, left
-- every library, or returned to one.
CREATE TABLE public.book_works (
    work_content_id text COLLATE "C" PRIMARY KEY
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    chosen_edition_id text COLLATE "C"
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE SET NULL,
    source_edition_id text COLLATE "C"
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE SET NULL,
    -- When the work took its current content ID, or last took account of an ID
    -- in a file or an Identify. Only a later one may change a catalog ID.
    anchored_at timestamp with time zone NOT NULL DEFAULT now(),
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_book_works_chosen_edition ON public.book_works (chosen_edition_id)
    WHERE chosen_edition_id IS NOT NULL;
CREATE INDEX idx_book_works_source_edition ON public.book_works (source_edition_id)
    WHERE source_edition_id IS NOT NULL;
CREATE INDEX idx_book_works_needs_refresh ON public.book_works (work_content_id)
    WHERE source_edition_id IS NULL;

-- The series of a work, one row. A table of its own, shaped like
-- audiobook_series and ebook_series: those two hold editions, and their
-- readers (Audiobookshelf's series, author and series counts) would count a
-- work's row as one more book.
CREATE TABLE public.book_series (
    content_id text COLLATE "C" PRIMARY KEY
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    series_name text NOT NULL,
    series_index numeric,
    updated_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX book_series_name_lower ON public.book_series (lower(series_name), series_index);

-- Editions that could not be linked, because other writers held their books.
-- Later scans skip their files as unchanged, so a full scan tries the due ones
-- again. A success removes the row.
CREATE TABLE public.book_link_retries (
    edition_content_id text COLLATE "C" PRIMARY KEY
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    failures integer NOT NULL DEFAULT 1,
    next_attempt_at timestamp with time zone NOT NULL
);

CREATE INDEX idx_book_link_retries_due ON public.book_link_retries (next_attempt_at);

-- Gives each work the library memberships of its editions, each with the
-- earliest date of any. The works are locked first, and each statement after
-- that reads a new snapshot, so a membership another transaction just added to
-- a second edition is seen. One statement makes all changes of a kind, and one
-- that would change nothing is skipped: each runs every statement trigger of the
-- table.
-- +goose StatementBegin
CREATE FUNCTION public.sync_book_work_libraries(p_works text[]) RETURNS void
    LANGUAGE plpgsql
AS $$
DECLARE
    gone_works text[];
    gone_folders integer[];
    dated_works text[];
    dated_folders integer[];
    dated_seen timestamp with time zone[];
    new_works text[];
    new_folders integer[];
    new_seen timestamp with time zone[];
BEGIN
    PERFORM 1 FROM public.media_items
    WHERE content_id = ANY(p_works)
    ORDER BY content_id
    FOR NO KEY UPDATE;

    SELECT array_agg(stale.work) FILTER (WHERE stale.seen IS NULL),
           array_agg(stale.folder) FILTER (WHERE stale.seen IS NULL),
           array_agg(stale.work) FILTER (WHERE stale.seen IS NOT NULL AND stale.present),
           array_agg(stale.folder) FILTER (WHERE stale.seen IS NOT NULL AND stale.present),
           array_agg(stale.seen) FILTER (WHERE stale.seen IS NOT NULL AND stale.present),
           array_agg(stale.work) FILTER (WHERE stale.seen IS NOT NULL AND NOT stale.present),
           array_agg(stale.folder) FILTER (WHERE stale.seen IS NOT NULL AND NOT stale.present),
           array_agg(stale.seen) FILTER (WHERE stale.seen IS NOT NULL AND NOT stale.present)
    INTO gone_works, gone_folders, dated_works, dated_folders, dated_seen, new_works, new_folders, new_seen
    FROM (
        SELECT COALESCE(want.work, have.content_id) AS work,
               COALESCE(want.folder, have.media_folder_id) AS folder,
               want.seen, have.content_id IS NOT NULL AS present
        FROM (SELECT be.work_content_id AS work, el.media_folder_id AS folder, MIN(el.first_seen_at) AS seen
              FROM public.book_editions be
              JOIN public.media_item_libraries el ON el.content_id = be.edition_content_id
              WHERE be.work_content_id = ANY(p_works)
              GROUP BY 1, 2) want
        FULL JOIN (SELECT mil.content_id, mil.media_folder_id, mil.first_seen_at
                   FROM public.media_item_libraries mil
                   -- Not a join: while the statistics know of no books yet, that would
                   -- read all of them on every call.
                   WHERE mil.content_id = ANY(p_works)
                     AND (SELECT w.type FROM public.media_items w WHERE w.content_id = mil.content_id) = 'book') have
          ON have.content_id = want.work AND have.media_folder_id = want.folder
        WHERE want.seen IS DISTINCT FROM have.first_seen_at
    ) stale;
    IF gone_works IS NOT NULL THEN
        DELETE FROM public.media_item_libraries mil
        USING unnest(gone_works, gone_folders) AS gone(work, folder)
        WHERE mil.content_id = gone.work AND mil.media_folder_id = gone.folder;
    END IF;
    IF dated_works IS NOT NULL THEN
        UPDATE public.media_item_libraries mil SET first_seen_at = dated.seen
        FROM unnest(dated_works, dated_folders, dated_seen) AS dated(work, folder, seen)
        WHERE mil.content_id = dated.work AND mil.media_folder_id = dated.folder;
    END IF;
    IF new_works IS NOT NULL THEN
        INSERT INTO public.media_item_libraries (content_id, media_folder_id, first_seen_at)
        SELECT * FROM unnest(new_works, new_folders, new_seen)
        ON CONFLICT (content_id, media_folder_id) DO NOTHING;
    END IF;

    -- The edition a work shows left every library while another is still in
    -- one, so the work needs that one's text and cover.
    UPDATE public.book_works bw
    SET source_edition_id = NULL, updated_at = now()
    WHERE bw.work_content_id = ANY(p_works)
      AND bw.source_edition_id IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM public.media_item_libraries el WHERE el.content_id = bw.source_edition_id)
      AND EXISTS (SELECT 1 FROM public.media_item_libraries wl WHERE wl.content_id = bw.work_content_id);
END;
$$;
-- +goose StatementEnd

-- Every scan, relink, merge and library delete changes edition memberships, so
-- the works follow them here rather than in each of those writers. Changes to
-- a work's own rows find no edition and stop.
--
-- An edition that leaves its last library, or returns to one, also changes what
-- its work shows: the text and cover come from the best edition that is in a
-- library, and the narrators from all of those. Clearing source_edition_id asks
-- for that refresh, so hiding a format and showing it again brings back the
-- book from before.
-- +goose StatementBegin
CREATE FUNCTION public.book_edition_libraries_changed() RETURNS trigger
    LANGUAGE plpgsql
AS $$
DECLARE
    works text[];
    stale text[];
BEGIN
    -- A session keeps the plan of its first call. Written as a join, one that
    -- began with a bulk change would read the whole table for each later row.
    SELECT array_agg(DISTINCT linked.work),
           array_agg(DISTINCT linked.work) FILTER (WHERE
               (SELECT count(*) FROM public.media_item_libraries el WHERE el.content_id = linked.content_id)
               = CASE TG_OP WHEN 'INSERT' THEN linked.changed WHEN 'DELETE' THEN 0 END)
    INTO works, stale
    FROM (SELECT c.content_id, count(*) AS changed,
                 (SELECT be.work_content_id FROM public.book_editions be
                  WHERE be.edition_content_id = c.content_id) AS work
          FROM changed_rows c
          GROUP BY c.content_id) linked
    WHERE linked.work IS NOT NULL;
    IF works IS NOT NULL THEN
        PERFORM public.sync_book_work_libraries(works);
    END IF;
    IF stale IS NOT NULL THEN
        UPDATE public.book_works bw
        SET source_edition_id = NULL, updated_at = now()
        WHERE bw.work_content_id = ANY(stale)
          AND bw.source_edition_id IS NOT NULL
          AND EXISTS (SELECT 1 FROM public.media_item_libraries wl WHERE wl.content_id = bw.work_content_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_book_edition_library_insert
    AFTER INSERT ON public.media_item_libraries
    REFERENCING NEW TABLE AS changed_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_edition_libraries_changed();
CREATE TRIGGER trg_book_edition_library_delete
    AFTER DELETE ON public.media_item_libraries
    REFERENCING OLD TABLE AS changed_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_edition_libraries_changed();
CREATE TRIGGER trg_book_edition_library_moved_from
    AFTER UPDATE ON public.media_item_libraries
    REFERENCING OLD TABLE AS changed_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_edition_libraries_changed();
CREATE TRIGGER trg_book_edition_library_moved_to
    AFTER UPDATE ON public.media_item_libraries
    REFERENCING NEW TABLE AS changed_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_edition_libraries_changed();

-- A work with no editions is deleted, whichever path deleted its last one. The
-- lock waits for a transaction adding an edition; the DELETE then reads a new
-- snapshot that has it. A work that keeps other editions loses what the deleted
-- one gave it: its libraries here, because the link is gone by the time the
-- trigger on the edition's own memberships runs, and its text and narrators at
-- the next refresh, which clearing source_edition_id asks for. An edition that
-- stays without a book gets its own search document again, and the document of
-- one that was deleted goes.
-- +goose StatementBegin
CREATE FUNCTION public.delete_empty_book_works() RETURNS trigger
    LANGUAGE plpgsql
AS $$
DECLARE
    works text[];
    deleted text[];
BEGIN
    SELECT array_agg(DISTINCT work_content_id) INTO works FROM old_rows;
    IF works IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM 1 FROM public.media_items
    WHERE content_id = ANY(works)
    ORDER BY content_id
    FOR UPDATE;
    WITH gone AS (
        DELETE FROM public.media_items w
        WHERE w.content_id = ANY(works)
          AND w.type = 'book'
          AND NOT EXISTS (SELECT 1 FROM public.book_editions be WHERE be.work_content_id = w.content_id)
        RETURNING w.content_id
    )
    SELECT array_agg(content_id) INTO deleted FROM gone;
    IF public.catalog_search_capture_enabled() THEN
        INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
        SELECT 'meilisearch', 'delete', id, '' FROM unnest(deleted) AS id
        UNION ALL
        SELECT 'meilisearch', 'upsert', edition_content_id, '' FROM old_rows
        UNION ALL
        SELECT 'meilisearch', 'upsert', id, '' FROM unnest(works) AS id WHERE id <> ALL(COALESCE(deleted, '{}'));
    END IF;
    PERFORM public.sync_book_work_libraries(works);
    UPDATE public.book_works SET source_edition_id = NULL, updated_at = now()
    WHERE work_content_id = ANY(works) AND source_edition_id IS NOT NULL;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_delete_empty_book_works
    AFTER DELETE ON public.book_editions
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.delete_empty_book_works();

-- How many editions a work has, and which of them describes it, decides which
-- search documents the work and its editions have (editionDocumentWhere in
-- internal/catalog). One event of the work is enough for all of them.
-- +goose StatementBegin
CREATE FUNCTION public.book_editions_search_changed() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT public.catalog_search_capture_enabled() THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'INSERT' THEN
        INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
        SELECT DISTINCT 'meilisearch', 'upsert', work_content_id, '' FROM new_rows;
    ELSE
        INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
        SELECT DISTINCT 'meilisearch', 'upsert', changed.work_content_id, ''
        FROM (SELECT o.edition_content_id, o.work_content_id, o.shown_order FROM old_rows o
              UNION ALL
              SELECT n.edition_content_id, n.work_content_id, n.shown_order FROM new_rows n) changed
        GROUP BY changed.edition_content_id, changed.work_content_id, changed.shown_order
        HAVING count(*) = 1;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_book_editions_search_insert
    AFTER INSERT ON public.book_editions
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_editions_search_changed();
CREATE TRIGGER trg_book_editions_search_update
    AFTER UPDATE ON public.book_editions
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION public.book_editions_search_changed();

-- What an admin locks on a work stands in the search documents of its editions
-- too. The writers of locks queue nothing for a change of the locks alone.
-- +goose StatementBegin
CREATE FUNCTION public.book_locks_search_changed() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF public.catalog_search_capture_enabled() THEN
        INSERT INTO public.catalog_search_index_events (provider, action, content_id, previous_content_id)
        VALUES ('meilisearch', 'upsert', NEW.content_id, '');
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_book_locks_search
    AFTER UPDATE OF locked_fields ON public.media_items
    FOR EACH ROW
    WHEN (NEW.type = 'book' AND OLD.locked_fields IS DISTINCT FROM NEW.locked_fields)
    EXECUTE FUNCTION public.book_locks_search_changed();

-- A work shows its source edition's cover by the same stored path. Image
-- caching, an upload and storage recovery all replace that path after the work
-- was refreshed, so the work follows it here.
-- +goose StatementBegin
CREATE FUNCTION public.sync_book_work_cover() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    UPDATE public.media_items w
    SET poster_path = NEW.poster_path,
        poster_thumbhash = NEW.poster_thumbhash,
        updated_at = now()
    FROM public.book_works bw
    WHERE bw.source_edition_id = NEW.content_id
      AND w.content_id = bw.work_content_id
      -- 10 locks every image and 14 the poster (metadata.FieldImages,
      -- metadata.FieldPoster).
      AND NOT (w.locked_fields && ARRAY[10, 14])
      AND (w.poster_path, w.poster_thumbhash) IS DISTINCT FROM (NEW.poster_path, NEW.poster_thumbhash);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_book_edition_cover
    AFTER UPDATE OF poster_path, poster_thumbhash ON public.media_items
    FOR EACH ROW
    WHEN (NEW.type IN ('audiobook', 'ebook')
          AND (OLD.poster_path, OLD.poster_thumbhash) IS DISTINCT FROM (NEW.poster_path, NEW.poster_thumbhash))
    EXECUTE FUNCTION public.sync_book_work_cover();

-- A work repeats the cached cover of its edition, whose own row already asked
-- for any size that is missing. Checking the work too would lock the one row of
-- the artwork backfill's state for every book, and could start that backfill
-- again.
DROP TRIGGER media_items_reopen_image_ladder ON public.media_items;
CREATE TRIGGER media_items_reopen_image_ladder
    AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_items
    FOR EACH ROW
    WHEN (NEW.type <> 'book')
    EXECUTE FUNCTION public.reopen_image_ladder_backfill('3', 'poster_path', 'poster', '%/w1000.%', 'logo_path', 'logo', '%/w1280.%', 'backdrop_path', 'backdrop', '%/w2560.%');

-- +goose Down
DROP TRIGGER IF EXISTS media_items_reopen_image_ladder ON public.media_items;
CREATE TRIGGER media_items_reopen_image_ladder
    AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_items
    FOR EACH ROW
    EXECUTE FUNCTION public.reopen_image_ladder_backfill('3', 'poster_path', 'poster', '%/w1000.%', 'logo_path', 'logo', '%/w1280.%', 'backdrop_path', 'backdrop', '%/w2560.%');
DROP TRIGGER IF EXISTS trg_book_edition_cover ON public.media_items;
DROP TRIGGER IF EXISTS trg_book_locks_search ON public.media_items;
DROP TRIGGER IF EXISTS trg_book_edition_library_moved_to ON public.media_item_libraries;
DROP TRIGGER IF EXISTS trg_book_edition_library_moved_from ON public.media_item_libraries;
DROP TRIGGER IF EXISTS trg_book_edition_library_delete ON public.media_item_libraries;
DROP TRIGGER IF EXISTS trg_book_edition_library_insert ON public.media_item_libraries;
DELETE FROM public.media_items WHERE type = 'book';
DROP INDEX IF EXISTS public.idx_media_items_locked_books;
DROP TABLE IF EXISTS public.book_link_retries;
DROP TABLE IF EXISTS public.book_series;
DROP TABLE IF EXISTS public.book_works;
DROP TABLE IF EXISTS public.book_editions;
DROP FUNCTION IF EXISTS public.sync_book_work_cover();
DROP FUNCTION IF EXISTS public.book_locks_search_changed();
DROP FUNCTION IF EXISTS public.book_editions_search_changed();
DROP FUNCTION IF EXISTS public.delete_empty_book_works();
DROP FUNCTION IF EXISTS public.book_edition_libraries_changed();
DROP FUNCTION IF EXISTS public.sync_book_work_libraries(text[]);
