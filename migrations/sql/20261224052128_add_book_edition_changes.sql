-- +goose Up
-- What an admin did to the editions of a book, so that it can be undone: linked
-- one, moved one out, or chose the one that describes the book. before holds the
-- decisions, links and choice it replaced and, for a link of two books, what
-- people had said about each. A row goes with its book and its edition, and
-- after 30 days (bookworks.recordChange).
CREATE TABLE public.book_edition_changes (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    work_content_id text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    edition_content_id text COLLATE "C" NOT NULL
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    action text NOT NULL CHECK (action IN ('link', 'move_out', 'choose')),
    -- Every edition of the books it touched. A later change of one of them
    -- must be undone first.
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
