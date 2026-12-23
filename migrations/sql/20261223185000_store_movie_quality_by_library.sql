-- +goose NO TRANSACTION
-- A listing for a viewer with a playback-quality ceiling leaves out a movie
-- that has no present file the viewer may play. Looking up every movie's files
-- made such listings several times slower, so the answer is stored on the
-- library membership row that listings read anyway.
--
-- movie_1080p_libraries is NULL when this library itself holds a present file
-- of the movie at 1080p or below, which is the usual case, and on every row
-- that is not a movie's. Otherwise it lists the libraries that do hold one,
-- '{}' when none does. movie_2160p_libraries is the same for the 2160p ceiling.
-- A viewer who sees the row may play the movie when the value is NULL or names
-- a library they can use (catalog.MembershipCeilingSQL).
--
-- Triggers keep the values, so every writer is covered, including a server
-- still running the previous version during an update.
-- catalog.SmartCountRefresher repairs what they miss, and fills the columns
-- shortly after this migration. Until then every movie is listed, as before.
--
-- Each statement commits on its own. One transaction would hold the membership
-- table while it waits for media_files, which deadlocks with a scan on another
-- server. Every statement can run again after an interruption.

-- +goose Up
ALTER TABLE public.media_item_libraries
    ADD COLUMN IF NOT EXISTS movie_1080p_libraries integer[],
    ADD COLUMN IF NOT EXISTS movie_2160p_libraries integer[];

-- The rank playback compares with a ceiling (access.QualityAllowed): 1080p is 3
-- and 2160p is 4. An unknown resolution ranks 0 and plays under any ceiling.
-- The trimmed characters are catalog.SQLTrimSpaceChars.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.playback_quality_rank(resolution text)
RETURNS integer
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$
    SELECT CASE UPPER(BTRIM(COALESCE(resolution, ''), E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'))
        WHEN '480P' THEN 1 WHEN '720P' THEN 2 WHEN '1080P' THEN 3
        WHEN '2160P' THEN 4 WHEN '4320P' THEN 5 ELSE 0 END;
$$;
-- +goose StatementEnd

-- The membership rows whose stored values differ from their movie's files, with
-- the values they should have.
CREATE OR REPLACE VIEW public.stale_movie_quality AS
SELECT mil.content_id, mil.media_folder_id, wanted.within_1080p, wanted.within_2160p
FROM public.media_item_libraries mil
JOIN public.media_items mi ON mi.content_id = mil.content_id
CROSS JOIN LATERAL (
    SELECT array_agg(DISTINCT mf.media_folder_id) FILTER (WHERE public.playback_quality_rank(mf.resolution) <= 3) AS within_1080p,
           array_agg(DISTINCT mf.media_folder_id) FILTER (WHERE public.playback_quality_rank(mf.resolution) <= 4) AS within_2160p
    FROM public.media_files mf
    WHERE mi.type = 'movie' AND mf.content_id = mil.content_id AND mf.missing_since IS NULL
) files
CROSS JOIN LATERAL (
    SELECT CASE WHEN mi.type <> 'movie' OR mil.media_folder_id = ANY(files.within_1080p) THEN NULL ELSE COALESCE(files.within_1080p, '{}') END AS within_1080p,
           CASE WHEN mi.type <> 'movie' OR mil.media_folder_id = ANY(files.within_2160p) THEN NULL ELSE COALESCE(files.within_2160p, '{}') END AS within_2160p
) wanted
WHERE wanted.within_1080p IS DISTINCT FROM mil.movie_1080p_libraries
   OR wanted.within_2160p IS DISTINCT FROM mil.movie_2160p_libraries;

-- Brings one item's stored values up to date. It never waits for a membership
-- row another transaction holds, which could deadlock, but leaves it to the
-- repair.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.refresh_movie_quality(item_id text)
RETURNS void
LANGUAGE plpgsql
AS $$
BEGIN
    -- Most writes change nothing here, and even an UPDATE of no rows would run
    -- the membership table's statement triggers.
    IF NOT EXISTS (SELECT 1 FROM public.stale_movie_quality WHERE content_id = item_id) THEN
        RETURN;
    END IF;
    WITH free AS MATERIALIZED (
        SELECT media_folder_id FROM public.media_item_libraries
        WHERE content_id = item_id
        FOR NO KEY UPDATE SKIP LOCKED
    )
    UPDATE public.media_item_libraries mil
    SET movie_1080p_libraries = stale.within_1080p,
        movie_2160p_libraries = stale.within_2160p
    FROM public.stale_movie_quality stale
    JOIN free ON free.media_folder_id = stale.media_folder_id
    WHERE stale.content_id = item_id
      AND mil.content_id = item_id AND mil.media_folder_id = stale.media_folder_id;
END;
$$;

CREATE OR REPLACE FUNCTION public.refresh_movie_quality_of_row()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM public.refresh_movie_quality(OLD.content_id);
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND NEW.content_id IS DISTINCT FROM OLD.content_id) THEN
        PERFORM public.refresh_movie_quality(NEW.content_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- Deferred to the commit, so that they see the transaction's final files, and
-- two transactions that change one movie at the same time rarely miss each other.
DROP TRIGGER IF EXISTS media_items_movie_quality ON public.media_items;
CREATE CONSTRAINT TRIGGER media_items_movie_quality
AFTER UPDATE OF type ON public.media_items
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (OLD.type IS DISTINCT FROM NEW.type AND 'movie' IN (OLD.type, NEW.type))
EXECUTE FUNCTION public.refresh_movie_quality_of_row();

DROP TRIGGER IF EXISTS media_item_libraries_movie_quality ON public.media_item_libraries;
CREATE CONSTRAINT TRIGGER media_item_libraries_movie_quality
AFTER INSERT OR UPDATE OF content_id, media_folder_id ON public.media_item_libraries
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION public.refresh_movie_quality_of_row();

DROP TRIGGER IF EXISTS media_files_movie_quality_insert ON public.media_files;
CREATE CONSTRAINT TRIGGER media_files_movie_quality_insert
AFTER INSERT ON public.media_files
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (NEW.content_id IS NOT NULL AND NEW.missing_since IS NULL)
EXECUTE FUNCTION public.refresh_movie_quality_of_row();

DROP TRIGGER IF EXISTS media_files_movie_quality_update ON public.media_files;
CREATE CONSTRAINT TRIGGER media_files_movie_quality_update
AFTER UPDATE OF content_id, media_folder_id, resolution, missing_since ON public.media_files
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (OLD.content_id IS DISTINCT FROM NEW.content_id
      OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id
      OR OLD.resolution IS DISTINCT FROM NEW.resolution
      OR (OLD.missing_since IS NULL) <> (NEW.missing_since IS NULL))
EXECUTE FUNCTION public.refresh_movie_quality_of_row();

DROP TRIGGER IF EXISTS media_files_movie_quality_delete ON public.media_files;
CREATE CONSTRAINT TRIGGER media_files_movie_quality_delete
AFTER DELETE ON public.media_files
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (OLD.content_id IS NOT NULL AND OLD.missing_since IS NULL)
EXECUTE FUNCTION public.refresh_movie_quality_of_row();

-- In a library of 4K releases little may play for a viewer limited to 1080p.
-- This lets a listing start from the titles that do (catalog.movieCeilingSQL
-- repeats the condition). Hardly any file is above 2160p, so that column needs
-- none. content_id stays out: with it, the planner looks each title of an
-- ordinary listing up here, once per library the viewer may use.
CREATE INDEX IF NOT EXISTS idx_media_item_libraries_movie_1080p
    ON public.media_item_libraries (media_folder_id)
    WHERE movie_1080p_libraries IS NULL OR movie_1080p_libraries > '{}';
ANALYZE public.media_item_libraries;

-- +goose Down
DROP TRIGGER IF EXISTS media_files_movie_quality_delete ON public.media_files;
DROP TRIGGER IF EXISTS media_files_movie_quality_update ON public.media_files;
DROP TRIGGER IF EXISTS media_files_movie_quality_insert ON public.media_files;
DROP TRIGGER IF EXISTS media_item_libraries_movie_quality ON public.media_item_libraries;
DROP TRIGGER IF EXISTS media_items_movie_quality ON public.media_items;
DROP FUNCTION IF EXISTS public.refresh_movie_quality_of_row();
DROP FUNCTION IF EXISTS public.refresh_movie_quality(text);
DROP VIEW IF EXISTS public.stale_movie_quality;
DROP FUNCTION IF EXISTS public.playback_quality_rank(text);
ALTER TABLE public.media_item_libraries
    DROP COLUMN IF EXISTS movie_1080p_libraries,
    DROP COLUMN IF EXISTS movie_2160p_libraries;
