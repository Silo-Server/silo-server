-- +goose Up
-- +goose StatementBegin
-- The Authors, Narrators and Series tabs list books. audiobook_group_stats, which
-- held the audiobooks of a library, now holds its books (type 'book') and the
-- audiobooks and ebooks that belong to none. A book has no files, so its length is
-- that of its longest audiobook in the library.
--
-- format is '' for the groups of all books. A library that shows both formats also
-- has 'audiobook' rows, the groups of its books with an audiobook, for the devices
-- that play nothing else.
--
-- Everything else is as migration 20261115202419 describes it, and
-- internal/catalog/audiobook_groups.go must keep matching this view.
-- book_formats are the formats the library showed at the last refresh. After an
-- admin changes them, the live query answers until the next one.
DROP MATERIALIZED VIEW public.audiobook_group_stats;

CREATE MATERIALIZED VIEW public.audiobook_group_stats AS
WITH lengths AS (
    SELECT library_id, content_id, MAX(duration_seconds) AS duration_seconds
    FROM (
        SELECT afs.media_folder_id AS library_id, afs.content_id, afs.duration_seconds
        FROM public.audiobook_item_file_stats afs
        UNION ALL
        SELECT afs.media_folder_id, be.work_content_id, afs.duration_seconds
        FROM public.audiobook_item_file_stats afs
        JOIN public.book_editions be ON be.edition_content_id = afs.content_id
        JOIN public.media_item_libraries mil
          ON mil.content_id = afs.content_id
         AND mil.media_folder_id = afs.media_folder_id
    ) edition
    GROUP BY library_id, content_id
),
audiobooks AS (
    SELECT DISTINCT mil.media_folder_id AS library_id, COALESCE(be.work_content_id, mi.content_id) AS content_id
    FROM public.media_items mi
    JOIN public.media_item_libraries mil ON mil.content_id = mi.content_id
    LEFT JOIN public.book_editions be ON be.edition_content_id = mi.content_id
    WHERE mi.type = 'audiobook'
),
books AS (
    SELECT
        mil.media_folder_id AS library_id,
        folder.book_formats,
        audiobooks.content_id IS NOT NULL AS has_audiobook,
        mi.content_id,
        NULLIF(mi.poster_path, '') IS NOT NULL AS has_poster,
        COALESCE(NULLIF(mi.sort_title, ''), mi.title) AS sort_title,
        COALESCE(lengths.duration_seconds, 0)::bigint AS duration_seconds
    FROM public.media_folders folder
    JOIN public.media_item_libraries mil ON mil.media_folder_id = folder.id
    JOIN public.media_items mi ON mi.content_id = mil.content_id
    LEFT JOIN lengths
           ON lengths.library_id = mil.media_folder_id
          AND lengths.content_id = mi.content_id
    LEFT JOIN audiobooks
           ON audiobooks.library_id = mil.media_folder_id
          AND audiobooks.content_id = mi.content_id
    WHERE folder.type = 'books'
      AND mi.type IN ('book', 'audiobook', 'ebook')
      AND NOT EXISTS (SELECT 1 FROM public.book_editions be WHERE be.edition_content_id = mi.content_id)
      AND NOT EXISTS (SELECT 1 FROM public.manga_chapters mc WHERE mc.chapter_content_id = mi.content_id)
),
series AS (
    SELECT content_id, series_name, series_index FROM public.book_series
    UNION ALL
    SELECT content_id, series_name, series_index FROM public.audiobook_series
    UNION ALL
    SELECT content_id, series_name, series_index FROM public.ebook_series
),
members AS (
    SELECT
        b.library_id,
        b.book_formats,
        b.has_audiobook,
        CASE ip.kind WHEN 7 THEN 'author' ELSE 'narrator' END AS group_by,
        LOWER(BTRIM(p.name)) AS group_key,
        MIN(BTRIM(p.name)) AS name,
        b.content_id,
        b.has_poster,
        NULL::numeric AS series_index,
        b.sort_title,
        b.duration_seconds
    FROM books b
    JOIN public.item_people ip ON ip.content_id = b.content_id AND ip.kind IN (7, 8)
    JOIN public.people p ON p.id = ip.person_id
    -- Two credits of a book can be people whose names differ in case only.
    GROUP BY b.library_id, b.book_formats, b.has_audiobook, ip.kind, LOWER(BTRIM(p.name)), b.content_id, b.has_poster, b.sort_title, b.duration_seconds
    UNION ALL
    SELECT
        b.library_id,
        b.book_formats,
        b.has_audiobook,
        'series',
        LOWER(BTRIM(s.series_name)),
        BTRIM(s.series_name),
        b.content_id,
        b.has_poster,
        s.series_index,
        b.sort_title,
        b.duration_seconds
    FROM books b
    JOIN series s ON s.content_id = b.content_id
)
SELECT
    library_id,
    group_by,
    listed.format,
    group_key,
    MIN(name) AS name,
    COUNT(*)::int AS item_count,
    COALESCE(SUM(duration_seconds), 0)::bigint AS total_duration_seconds,
    array_agg(content_id ORDER BY has_poster DESC, series_index NULLS LAST, sort_title, content_id) AS content_ids,
    book_formats
FROM members
JOIN (VALUES ('', FALSE), ('audiobook', TRUE)) AS listed (format, audiobooks_only)
  ON NOT listed.audiobooks_only OR (members.has_audiobook AND cardinality(members.book_formats) > 1)
GROUP BY library_id, book_formats, group_by, listed.format, group_key
WITH DATA;

CREATE UNIQUE INDEX audiobook_group_stats_key
    ON public.audiobook_group_stats (library_id, group_by, format, group_key);
CREATE INDEX audiobook_group_stats_count
    ON public.audiobook_group_stats (library_id, group_by, format, item_count DESC, group_key);
CREATE INDEX audiobook_group_stats_duration
    ON public.audiobook_group_stats (library_id, group_by, format, total_duration_seconds DESC, group_key);
ANALYZE public.audiobook_group_stats;

UPDATE public.audiobook_group_stats_refresh SET refreshed_at = now();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP MATERIALIZED VIEW public.audiobook_group_stats;

CREATE MATERIALIZED VIEW public.audiobook_group_stats AS
WITH books AS (
    SELECT
        mil.media_folder_id AS library_id,
        mi.content_id,
        NULLIF(mi.poster_path, '') IS NOT NULL AS has_poster,
        COALESCE(NULLIF(mi.sort_title, ''), mi.title) AS sort_title,
        COALESCE(afs.duration_seconds, 0)::bigint AS duration_seconds
    FROM public.media_items mi
    JOIN public.media_item_libraries mil ON mil.content_id = mi.content_id
    LEFT JOIN public.audiobook_item_file_stats afs
           ON afs.media_folder_id = mil.media_folder_id
          AND afs.content_id = mi.content_id
    WHERE mi.type = 'audiobook'
),
members AS (
    SELECT
        b.library_id,
        CASE ip.kind WHEN 7 THEN 'author' ELSE 'narrator' END AS group_by,
        LOWER(BTRIM(p.name)) AS group_key,
        BTRIM(p.name) AS name,
        b.content_id,
        b.has_poster,
        NULL::numeric AS series_index,
        b.sort_title,
        b.duration_seconds
    FROM books b
    JOIN public.item_people ip ON ip.content_id = b.content_id AND ip.kind IN (7, 8)
    JOIN public.people p ON p.id = ip.person_id
    UNION ALL
    SELECT
        b.library_id,
        'series',
        LOWER(BTRIM(s.series_name)),
        BTRIM(s.series_name),
        b.content_id,
        b.has_poster,
        s.series_index,
        b.sort_title,
        b.duration_seconds
    FROM books b
    JOIN public.audiobook_series s ON s.content_id = b.content_id
)
SELECT
    library_id,
    group_by,
    group_key,
    MIN(name) AS name,
    COUNT(*)::int AS item_count,
    COALESCE(SUM(duration_seconds), 0)::bigint AS total_duration_seconds,
    array_agg(content_id ORDER BY has_poster DESC, series_index NULLS LAST, sort_title, content_id) AS content_ids
FROM members
GROUP BY library_id, group_by, group_key
WITH DATA;

CREATE UNIQUE INDEX audiobook_group_stats_key
    ON public.audiobook_group_stats (library_id, group_by, group_key);
CREATE INDEX audiobook_group_stats_count
    ON public.audiobook_group_stats (library_id, group_by, item_count DESC, group_key);
CREATE INDEX audiobook_group_stats_duration
    ON public.audiobook_group_stats (library_id, group_by, total_duration_seconds DESC, group_key);
ANALYZE public.audiobook_group_stats;
-- +goose StatementEnd
