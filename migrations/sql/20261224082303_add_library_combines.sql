-- +goose Up
-- Combining two books libraries runs in batches, so a stopped server leaves
-- books in both. A row without finished_at keeps scans, edits and deletes away
-- from the two libraries until a job has moved the rest.
--
-- plan is what the administrator agreed to. The run reads from it what the
-- libraries were like before it started. The source library is gone at the end
-- and the row stays, for a job that is run again after that.
CREATE TABLE public.library_combines (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_library_id integer NOT NULL,
    target_library_id integer NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    revision text NOT NULL,
    plan jsonb NOT NULL,
    access_done boolean NOT NULL DEFAULT false,
    created_by integer REFERENCES public.users(id) ON DELETE SET NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    finished_at timestamp with time zone,
    CONSTRAINT library_combines_two_libraries CHECK (source_library_id <> target_library_id)
);

CREATE INDEX idx_library_combines_target ON public.library_combines (target_library_id);
CREATE INDEX idx_library_combines_unfinished ON public.library_combines (source_library_id) WHERE finished_at IS NULL;
CREATE INDEX idx_library_combines_created_by ON public.library_combines (created_by) WHERE created_by IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS public.library_combines;
