-- +goose Up
-- One parent per catalog title, even when the last selection has finished.
-- Existing request IDs and everything referencing them remain selection IDs.
CREATE TABLE public.media_request_titles (
    media_type text NOT NULL,
    provider text NOT NULL,
    tmdb_id integer NOT NULL,
    PRIMARY KEY (media_type, provider, tmdb_id)
);

INSERT INTO public.media_request_titles (media_type, provider, tmdb_id)
SELECT DISTINCT media_type, provider, tmdb_id FROM public.media_requests;

ALTER TABLE public.media_requests ADD CONSTRAINT media_requests_title_fk
    FOREIGN KEY (media_type, provider, tmdb_id)
    REFERENCES public.media_request_titles (media_type, provider, tmdb_id);

-- An older writer only understands one active request per title. Keep its
-- old conflict behaviour even when it races a new selection-aware writer.
-- New writers lock the parent and mark just this selection in their transaction.
-- +goose StatementBegin
CREATE FUNCTION public.ensure_media_request_title() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('silo.request_selection', true) = NEW.id THEN
        RETURN NEW;
    END IF;
    INSERT INTO public.media_request_titles (media_type, provider, tmdb_id)
    VALUES (NEW.media_type, NEW.provider, NEW.tmdb_id) ON CONFLICT DO NOTHING;
    IF NEW.outcome = 'active' AND NEW.status <> 'completed' THEN
        -- An old retry already holds the selection row. Do not wait behind
        -- an admission holding the parent and waiting for that selection.
        PERFORM 1 FROM public.media_request_titles
        WHERE media_type = NEW.media_type AND provider = NEW.provider AND tmdb_id = NEW.tmdb_id
        FOR UPDATE NOWAIT;
        IF EXISTS (
            SELECT 1 FROM public.media_requests r
            WHERE r.media_type = NEW.media_type AND r.provider = NEW.provider AND r.tmdb_id = NEW.tmdb_id
              AND r.id <> NEW.id AND r.outcome = 'active'
              AND (r.status <> 'completed' OR EXISTS (
                  SELECT 1 FROM public.media_request_targets t WHERE t.request_id = r.id
                    AND t.status IN ('queued','downloading') AND t.job->>'optional' = 'true'
              ))
        ) THEN
            RAISE unique_violation USING MESSAGE = 'Title already requested';
        END IF;
    END IF;
    RETURN NEW;
EXCEPTION WHEN lock_not_available THEN
    RAISE unique_violation USING MESSAGE = 'Concurrent request for this title';
END $$;
-- +goose StatementEnd
CREATE TRIGGER media_requests_title_insert BEFORE INSERT ON public.media_requests
FOR EACH ROW EXECUTE FUNCTION public.ensure_media_request_title();
CREATE TRIGGER media_requests_title_retry BEFORE UPDATE OF outcome ON public.media_requests
FOR EACH ROW WHEN (OLD.outcome <> 'active' AND NEW.outcome = 'active' AND NEW.status <> 'completed')
EXECUTE FUNCTION public.ensure_media_request_title();

-- Exact repeats are also rejected by PostgreSQL. Cross-version combinations,
-- automatic companions and overlapping seasons are checked under the parent lock.
DROP INDEX public.idx_media_requests_active_tmdb;
CREATE UNIQUE INDEX media_requests_active_selection
    ON public.media_requests (media_type, provider, tmdb_id,
        COALESCE(requester_choices->'intent'->>'selection', 'automatic'), seasons)
    WHERE outcome = 'active' AND status <> 'completed';
CREATE INDEX media_requests_title ON public.media_requests (media_type, provider, tmdb_id);

-- +goose Down
-- Rebuilding the unique index first refuses rollback with live siblings.
CREATE UNIQUE INDEX idx_media_requests_active_tmdb
    ON public.media_requests (media_type, provider, tmdb_id)
    WHERE outcome = 'active' AND status <> 'completed';
DROP INDEX public.media_requests_active_selection;
DROP INDEX public.media_requests_title;
DROP TRIGGER media_requests_title_insert ON public.media_requests;
DROP TRIGGER media_requests_title_retry ON public.media_requests;
DROP FUNCTION public.ensure_media_request_title();
ALTER TABLE public.media_requests DROP CONSTRAINT media_requests_title_fk;
DROP TABLE public.media_request_titles;
