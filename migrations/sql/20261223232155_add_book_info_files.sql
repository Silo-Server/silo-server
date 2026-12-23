-- +goose Up
-- What a scan read from the files that describe a book: its info files
-- (<book name>.opf, metadata.json, metadata.opf) and the work id tags in its
-- folder or file name. A row exists only for a book that has any. The scan
-- compares fingerprint to notice an info file that was added, edited or
-- removed. See docs/architecture/audiobook-metadata.md, "Info files".
CREATE TABLE public.book_info_files (
    media_folder_id INTEGER NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    -- The book's media_files.observed_root_path: an ebook file, an audiobook
    -- folder, or a loose audiobook file.
    root_path       TEXT NOT NULL,
    content_id      TEXT COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    fingerprint     TEXT NOT NULL,
    -- What the info files said at the last read, so a value they stop giving
    -- can be taken back.
    info            JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- What an audiobook's tags said, so a changed info file does not need the
    -- audio probed again. NULL for an ebook.
    tags            JSONB,
    -- The work ids the files name, by key. media_item_work_ids holds the
    -- item's claims, which its files share.
    work_ids        JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(work_ids) = 'object'),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (media_folder_id, root_path)
);

CREATE INDEX idx_book_info_files_content ON public.book_info_files (content_id);

ALTER TABLE public.media_item_work_ids
    DROP CONSTRAINT IF EXISTS media_item_work_ids_evidence_check,
    ADD CONSTRAINT media_item_work_ids_evidence_check
        CHECK (evidence IN ('isbn', 'title_author', 'unknown', 'file'));

-- Until now an ISBN on an audiobook came from a match, and marked the book as
-- matched. The scanner now stores the files' own ISBN there too, so the row no
-- longer marks a match. Record the match of a book it alone marked.
INSERT INTO public.audiobook_enrichment_state (content_id, outcome, completed_at, updated_at)
SELECT p.content_id, 'success', now(), now()
FROM public.media_item_provider_ids p
WHERE p.item_type = 'audiobook'
  AND p.provider = 'isbn'
  AND NOT EXISTS (
      SELECT 1 FROM public.media_item_provider_ids other
      WHERE other.content_id = p.content_id AND other.provider NOT IN ('asin', 'isbn')
  )
ON CONFLICT (content_id) DO UPDATE SET
    outcome = 'success',
    completed_at = COALESCE(audiobook_enrichment_state.completed_at, now()),
    next_attempt_at = NULL,
    updated_at = now()
WHERE audiobook_enrichment_state.outcome IS DISTINCT FROM 'success';

-- +goose Down
DELETE FROM public.media_item_work_ids WHERE source = 'file' OR evidence = 'file';

ALTER TABLE public.media_item_work_ids
    DROP CONSTRAINT IF EXISTS media_item_work_ids_evidence_check,
    ADD CONSTRAINT media_item_work_ids_evidence_check
        CHECK (evidence IN ('isbn', 'title_author', 'unknown'));

DROP TABLE IF EXISTS public.book_info_files;
