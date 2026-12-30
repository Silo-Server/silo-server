-- +goose NO TRANSACTION

-- +goose Up
-- The last read of a book's own files that was applied to its item: its info
-- files (<book name>.opf, metadata.json, metadata.opf), the work id tags in its
-- folder or file name and, for an audiobook, its tags. The scan compares
-- fingerprint to notice an info file that was added, edited or removed. See
-- docs/architecture/audiobook-metadata.md, "Info files".
CREATE TABLE IF NOT EXISTS public.book_info_files (
    media_folder_id INTEGER NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    -- The book's media_files.observed_root_path: an ebook file, an audiobook
    -- folder, or a loose audiobook file.
    root_path       TEXT NOT NULL,
    content_id      TEXT COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    fingerprint     TEXT NOT NULL DEFAULT '',
    -- What each info file said, and the name tags' ids. NULL when no read was
    -- applied yet, because an info file could not be read and an earlier build
    -- may have used it; fingerprint is then what was tried.
    info            JSONB,
    -- What an audiobook's tags said, so a changed info file does not need the
    -- audio probed again. NULL for an ebook.
    tags            JSONB,
    -- What all the book's files said together: info files over tags over its
    -- path. The next read changes a field only when this did.
    applied         JSONB,
    -- The ISBN-13 the book's files give. An ebook's is copied to
    -- media_item_provider_ids; an audiobook's is no provider identity, since files
    -- often carry the print edition's.
    isbn            TEXT,
    -- The work ids the files name, by key. media_item_work_ids holds the
    -- item's claims, which its files share.
    work_ids        JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(work_ids) = 'object'),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (media_folder_id, root_path)
);

CREATE INDEX IF NOT EXISTS idx_book_info_files_content ON public.book_info_files (content_id);
CREATE INDEX IF NOT EXISTS idx_book_info_files_isbn ON public.book_info_files (isbn) WHERE isbn IS NOT NULL;

-- Scans look for claims their files no longer make. A failed concurrent build
-- leaves an invalid index, so drop before building.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_item_work_ids_file;
CREATE INDEX CONCURRENTLY idx_media_item_work_ids_file ON public.media_item_work_ids (content_id) WHERE source = 'file';

-- Scans look for the row of a renamed book by the size of its file. Only books,
-- so that the index costs other libraries nothing.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_book_size;
CREATE INDEX CONCURRENTLY idx_media_files_book_size ON public.media_files (file_size)
    WHERE base_type IN ('audiobook', 'ebook');

-- NOT VALID holds the table's ACCESS EXCLUSIVE lock only to record the
-- constraint; VALIDATE scans under SHARE UPDATE EXCLUSIVE, which lets reads and
-- writes through. Every step can run again after a failure.
ALTER TABLE public.media_item_work_ids
    DROP CONSTRAINT IF EXISTS media_item_work_ids_evidence_check,
    ADD CONSTRAINT media_item_work_ids_evidence_check
        CHECK (evidence IN ('isbn', 'title_author', 'unknown', 'file')) NOT VALID;

ALTER TABLE public.media_item_work_ids
    VALIDATE CONSTRAINT media_item_work_ids_evidence_check;

-- +goose Down
DELETE FROM public.media_item_work_ids WHERE source = 'file' OR evidence = 'file';

ALTER TABLE public.media_item_work_ids
    DROP CONSTRAINT IF EXISTS media_item_work_ids_evidence_check,
    ADD CONSTRAINT media_item_work_ids_evidence_check
        CHECK (evidence IN ('isbn', 'title_author', 'unknown')) NOT VALID;

ALTER TABLE public.media_item_work_ids
    VALIDATE CONSTRAINT media_item_work_ids_evidence_check;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_book_size;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_item_work_ids_file;
DROP TABLE IF EXISTS public.book_info_files;
