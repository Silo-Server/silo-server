-- +goose NO TRANSACTION

-- +goose Up
-- What a scan read from the files that describe a book: its info files
-- (<book name>.opf, metadata.json, metadata.opf), the work id tags in its
-- folder or file name and, for an audiobook, its tags. Every audiobook read has
-- a row; an ebook has one only when its files give something kept here. The scan
-- compares fingerprint to notice an info file that was added, edited or
-- removed. See docs/architecture/audiobook-metadata.md, "Info files".
CREATE TABLE IF NOT EXISTS public.book_info_files (
    media_folder_id INTEGER NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    -- The book's media_files.observed_root_path: an ebook file, an audiobook
    -- folder, or a loose audiobook file.
    root_path       TEXT NOT NULL,
    content_id      TEXT COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    fingerprint     TEXT NOT NULL DEFAULT '',
    -- What each info file said when it was last readable, and the name tags' ids.
    info            JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- What an audiobook's tags said, so a changed info file does not need the
    -- audio probed again. NULL for an ebook.
    tags            JSONB,
    -- The ISBN-13 an audiobook's files give. It is no provider identity: files
    -- often carry the print edition's. NULL for an ebook, whose ISBN is in
    -- media_item_provider_ids.
    isbn            TEXT,
    -- The work ids the files name, by key. media_item_work_ids holds the
    -- item's claims, which its files share.
    work_ids        JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(work_ids) = 'object'),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (media_folder_id, root_path)
);

CREATE INDEX IF NOT EXISTS idx_book_info_files_content ON public.book_info_files (content_id);
CREATE INDEX IF NOT EXISTS idx_book_info_files_isbn ON public.book_info_files (isbn) WHERE isbn IS NOT NULL;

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

DROP TABLE IF EXISTS public.book_info_files;
