-- +goose Up
-- The last change an admin made to the editions of a book, so that it can be
-- undone for an hour: linked one, moved one out, or chose the one that describes
-- the book. before holds what it replaced and how it left things
-- (bookworks.changeRecord). A row goes with its book and its edition, with the
-- next change of one of its editions, and in the hourly run of the task that
-- groups editions.
CREATE TABLE public.book_edition_changes (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    work_content_id text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    edition_content_id text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    action text NOT NULL CHECK (action IN ('link', 'move_out', 'choose')),
    -- Every edition of the books it touched.
    editions text[] NOT NULL,
    before jsonb NOT NULL,
    created_by integer REFERENCES public.users(id) ON DELETE SET NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_book_edition_changes_work ON public.book_edition_changes (work_content_id, id DESC);
CREATE INDEX idx_book_edition_changes_edition ON public.book_edition_changes (edition_content_id);
CREATE INDEX idx_book_edition_changes_editions ON public.book_edition_changes USING gin (editions);
CREATE INDEX idx_book_edition_changes_created_by ON public.book_edition_changes (created_by) WHERE created_by IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS public.book_edition_changes;
