-- +goose NO TRANSACTION
-- A listing for a viewer with a playback-quality ceiling leaves out a movie
-- that has no present file the viewer may play. Looking up every movie's files
-- made such listings several times slower, so the answer is stored on the
-- library membership row that listings read anyway.
--
-- media_item_libraries.movie_1080p_libraries is NULL when this library itself
-- holds a present file of the movie at 1080p or below, which is the usual case,
-- and on every row that is not a movie's. Otherwise it lists the libraries that
-- do hold one, '{}' when none does. movie_2160p_libraries is the same for the
-- 2160p ceiling. A viewer who sees the row may play the movie when the value is
-- NULL or names a library they can use (catalog.MembershipCeilingSQL).
--
-- Triggers keep the values, so every writer is covered, including a server
-- still running the previous version during an update. They only note the items
-- a transaction touches; the values are brought up to date once, as it commits.

-- +goose Up
ALTER TABLE public.media_item_libraries
    ADD COLUMN IF NOT EXISTS movie_1080p_libraries integer[],
    ADD COLUMN IF NOT EXISTS movie_2160p_libraries integer[];

-- The items each open transaction has touched. A transaction's rows are gone
-- before it commits, so the table is always empty to others and needs no WAL.
CREATE UNLOGGED TABLE IF NOT EXISTS public.movie_quality_pending (
    tx xid8 NOT NULL,
    content_id text COLLATE "C" NOT NULL,
    retyped boolean NOT NULL,
    CONSTRAINT movie_quality_pending_pkey PRIMARY KEY (tx, content_id)
);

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

-- The membership rows of the given movies whose stored values differ from
-- their files.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.stale_movie_quality_libraries(movie_ids text[])
RETURNS TABLE (content_id text, media_folder_id integer, within_1080p integer[], within_2160p integer[])
LANGUAGE sql STABLE
AS $$
    WITH playable AS (
        SELECT mf.content_id,
               COALESCE(array_agg(DISTINCT mf.media_folder_id) FILTER (WHERE public.playback_quality_rank(mf.resolution) <= 3), '{}') AS within_1080p,
               COALESCE(array_agg(DISTINCT mf.media_folder_id) FILTER (WHERE public.playback_quality_rank(mf.resolution) <= 4), '{}') AS within_2160p
        FROM public.media_files mf
        WHERE mf.content_id = ANY(movie_ids) AND mf.missing_since IS NULL
        GROUP BY mf.content_id
    ), wanted AS (
        SELECT mil.content_id, mil.media_folder_id, mil.movie_1080p_libraries, mil.movie_2160p_libraries,
               CASE WHEN mil.media_folder_id = ANY(playable.within_1080p) THEN NULL ELSE COALESCE(playable.within_1080p, '{}') END AS within_1080p,
               CASE WHEN mil.media_folder_id = ANY(playable.within_2160p) THEN NULL ELSE COALESCE(playable.within_2160p, '{}') END AS within_2160p
        FROM public.media_item_libraries mil
        LEFT JOIN playable ON playable.content_id = mil.content_id
        WHERE mil.content_id = ANY(movie_ids)
    )
    SELECT wanted.content_id, wanted.media_folder_id, wanted.within_1080p, wanted.within_2160p
    FROM wanted
    WHERE wanted.within_1080p IS DISTINCT FROM wanted.movie_1080p_libraries
       OR wanted.within_2160p IS DISTINCT FROM wanted.movie_2160p_libraries;
$$;
-- +goose StatementEnd

-- Brings the stored values of the movies among item_ids up to date. retyped_ids
-- are those of them that became a movie or stopped being one.
--
-- A file and a membership can be written at the same time by two transactions
-- that do not see each other's row, for example by scans of a 1080p and a 2160p
-- library. So each takes the movie's lock and reads in a later statement: the
-- second one sees the first one's row. The first lock is shared by writers of
-- an item's files and exclusive for a change of its type, so that a series'
-- episodes do not wait for each other and still cannot miss it becoming a movie.
--
-- The locks are taken in one order, and there are 512 of each so that a bulk
-- write cannot fill the lock table. This must run as the transaction commits,
-- when it takes no other locks but those of the rows written here: taken any
-- earlier, these would deadlock with the locks writers hold on files, items and
-- memberships.
--
-- The plans are generic because planning again for each array would take most
-- of the time of a write that changes one file. A plan kept from when a new
-- library was still empty would scan the growing tables, so it may not.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.refresh_movie_quality_libraries(item_ids text[], retyped_ids text[])
RETURNS void
LANGUAGE plpgsql
SET plan_cache_mode = force_generic_plan
SET enable_seqscan = off
AS $$
DECLARE
    movie_ids text[];
BEGIN
    PERFORM CASE WHEN fence.retyped THEN pg_advisory_xact_lock(fence.key) ELSE pg_advisory_xact_lock_shared(fence.key) END
    FROM (
        SELECT hashtextextended('movie-quality-type:' || (hashtext(id) & 511), 0) AS key,
               COALESCE(bool_or(id = ANY(retyped_ids)), false) AS retyped
        FROM unnest(item_ids) AS id
        GROUP BY 1
        ORDER BY 1
    ) fence;

    SELECT array_agg(mi.content_id) INTO movie_ids
    FROM public.media_items mi
    WHERE mi.content_id = ANY(item_ids) AND mi.type = 'movie';

    IF retyped_ids IS NOT NULL THEN
        UPDATE public.media_item_libraries mil
        SET movie_1080p_libraries = NULL, movie_2160p_libraries = NULL
        WHERE mil.content_id = ANY(retyped_ids)
          AND NOT (mil.content_id = ANY(COALESCE(movie_ids, '{}')))
          AND (mil.movie_1080p_libraries IS NOT NULL OR mil.movie_2160p_libraries IS NOT NULL);
    END IF;
    IF movie_ids IS NULL THEN
        RETURN;
    END IF;

    PERFORM pg_advisory_xact_lock(movie.key)
    FROM (
        SELECT DISTINCT hashtextextended('movie-quality:' || (hashtext(id) & 511), 0) AS key
        FROM unnest(movie_ids) AS id
        ORDER BY 1
    ) movie;

    -- Most writes change nothing here. Even an UPDATE of no rows would run the
    -- membership table's statement triggers.
    PERFORM 1 FROM public.stale_movie_quality_libraries(movie_ids);
    IF FOUND THEN
        UPDATE public.media_item_libraries mil
        SET movie_1080p_libraries = stale.within_1080p,
            movie_2160p_libraries = stale.within_2160p
        FROM public.stale_movie_quality_libraries(movie_ids) stale
        WHERE mil.content_id = stale.content_id
          AND mil.media_folder_id = stale.media_folder_id;
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.apply_movie_quality_pending()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    item_ids text[];
    retyped_ids text[];
BEGIN
    -- The first of the transaction's rows to get here does the work for all.
    WITH mine AS (
        DELETE FROM public.movie_quality_pending
        WHERE tx = pg_current_xact_id()
        RETURNING content_id, retyped
    )
    SELECT array_agg(content_id), array_agg(content_id) FILTER (WHERE retyped)
    INTO item_ids, retyped_ids
    FROM mine;
    IF item_ids IS NOT NULL THEN
        PERFORM public.refresh_movie_quality_libraries(item_ids, retyped_ids);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.note_movie_quality_file()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP <> 'INSERT' AND OLD.content_id IS NOT NULL THEN
        INSERT INTO public.movie_quality_pending (tx, content_id, retyped)
        VALUES (pg_current_xact_id(), OLD.content_id, false)
        ON CONFLICT DO NOTHING;
    END IF;
    IF TG_OP <> 'DELETE' AND NEW.content_id IS NOT NULL THEN
        INSERT INTO public.movie_quality_pending (tx, content_id, retyped)
        VALUES (pg_current_xact_id(), NEW.content_id, false)
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- For a new or moved membership, and with an argument for an item that becomes
-- a movie or stops being one.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.note_movie_quality_item()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    INSERT INTO public.movie_quality_pending AS pending (tx, content_id, retyped)
    VALUES (pg_current_xact_id(), NEW.content_id, TG_NARGS > 0)
    ON CONFLICT (tx, content_id) DO UPDATE SET retyped = true
    WHERE EXCLUDED.retyped AND NOT pending.retyped;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS movie_quality_pending_apply ON public.movie_quality_pending;
CREATE CONSTRAINT TRIGGER movie_quality_pending_apply
AFTER INSERT ON public.movie_quality_pending
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION public.apply_movie_quality_pending();

CREATE OR REPLACE TRIGGER media_items_movie_quality_type
AFTER UPDATE OF type ON public.media_items
FOR EACH ROW
WHEN (OLD.type IS DISTINCT FROM NEW.type AND 'movie' IN (OLD.type, NEW.type))
EXECUTE FUNCTION public.note_movie_quality_item('retyped');

CREATE OR REPLACE TRIGGER media_item_libraries_movie_quality_insert
AFTER INSERT ON public.media_item_libraries
FOR EACH ROW EXECUTE FUNCTION public.note_movie_quality_item();

CREATE OR REPLACE TRIGGER media_item_libraries_movie_quality_move
AFTER UPDATE OF content_id, media_folder_id ON public.media_item_libraries
FOR EACH ROW
WHEN (OLD.content_id IS DISTINCT FROM NEW.content_id OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id)
EXECUTE FUNCTION public.note_movie_quality_item();

CREATE OR REPLACE TRIGGER media_files_movie_quality_insert
AFTER INSERT ON public.media_files
FOR EACH ROW
WHEN (NEW.content_id IS NOT NULL AND NEW.missing_since IS NULL)
EXECUTE FUNCTION public.note_movie_quality_file();

CREATE OR REPLACE TRIGGER media_files_movie_quality_update
AFTER UPDATE OF content_id, media_folder_id, resolution, missing_since ON public.media_files
FOR EACH ROW
WHEN ((OLD.missing_since IS NULL OR NEW.missing_since IS NULL)
      AND (OLD.content_id IS DISTINCT FROM NEW.content_id
           OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id
           OR OLD.resolution IS DISTINCT FROM NEW.resolution
           OR (OLD.missing_since IS NULL) <> (NEW.missing_since IS NULL)))
EXECUTE FUNCTION public.note_movie_quality_file();

CREATE OR REPLACE TRIGGER media_files_movie_quality_delete
AFTER DELETE ON public.media_files
FOR EACH ROW
WHEN (OLD.content_id IS NOT NULL AND OLD.missing_since IS NULL)
EXECUTE FUNCTION public.note_movie_quality_file();

-- The triggers above already keep new writes, so the backfill can run beside
-- them. It commits every 1000 movies and writes only rows whose value is wrong,
-- so an interrupted run repeats safely, whatever triggers it had installed.
-- +goose StatementBegin
CREATE OR REPLACE PROCEDURE public.backfill_movie_quality_libraries()
LANGUAGE plpgsql
AS $$
DECLARE
    last_content_id text := '';
    item_ids text[];
BEGIN
    SELECT array_agg(DISTINCT mil.content_id) INTO item_ids
    FROM public.media_item_libraries mil
    JOIN public.media_items mi ON mi.content_id = mil.content_id AND mi.type <> 'movie'
    WHERE mil.movie_1080p_libraries IS NOT NULL OR mil.movie_2160p_libraries IS NOT NULL;
    IF item_ids IS NOT NULL THEN
        PERFORM public.refresh_movie_quality_libraries(item_ids, item_ids);
    END IF;
    COMMIT;

    LOOP
        SELECT array_agg(batch.content_id ORDER BY batch.content_id) INTO item_ids
        FROM (
            SELECT mi.content_id FROM public.media_items mi
            WHERE mi.content_id > last_content_id AND mi.type = 'movie'
            ORDER BY mi.content_id LIMIT 1000
        ) batch;
        EXIT WHEN item_ids IS NULL;

        PERFORM public.refresh_movie_quality_libraries(item_ids, NULL);
        last_content_id := item_ids[cardinality(item_ids)];
        COMMIT;
    END LOOP;
END;
$$;
-- +goose StatementEnd

CALL public.backfill_movie_quality_libraries();
DROP PROCEDURE public.backfill_movie_quality_libraries();

-- In a library of 4K releases little may play for a viewer limited to 1080p.
-- The statistics tell the planner that this depends on the library, and the
-- index leads to the few titles that do. Hardly any file is above 2160p, so that
-- column needs neither. Dropping first clears an invalid index left by an
-- interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_item_libraries_movie_1080p;
CREATE INDEX CONCURRENTLY idx_media_item_libraries_movie_1080p
    ON public.media_item_libraries (movie_1080p_libraries, media_folder_id, content_id);
CREATE STATISTICS IF NOT EXISTS public.media_item_libraries_movie_1080p (mcv)
    ON media_folder_id, movie_1080p_libraries FROM public.media_item_libraries;
ANALYZE public.media_item_libraries;

-- +goose Down
DROP STATISTICS IF EXISTS public.media_item_libraries_movie_1080p;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_item_libraries_movie_1080p;
DROP PROCEDURE IF EXISTS public.backfill_movie_quality_libraries();
DROP TRIGGER IF EXISTS media_files_movie_quality_delete ON public.media_files;
DROP TRIGGER IF EXISTS media_files_movie_quality_update ON public.media_files;
DROP TRIGGER IF EXISTS media_files_movie_quality_insert ON public.media_files;
DROP TRIGGER IF EXISTS media_item_libraries_movie_quality_move ON public.media_item_libraries;
DROP TRIGGER IF EXISTS media_item_libraries_movie_quality_insert ON public.media_item_libraries;
DROP TRIGGER IF EXISTS media_items_movie_quality_type ON public.media_items;
DROP TABLE IF EXISTS public.movie_quality_pending;
DROP FUNCTION IF EXISTS public.note_movie_quality_item();
DROP FUNCTION IF EXISTS public.note_movie_quality_file();
DROP FUNCTION IF EXISTS public.apply_movie_quality_pending();
DROP FUNCTION IF EXISTS public.refresh_movie_quality_libraries(text[], text[]);
DROP FUNCTION IF EXISTS public.stale_movie_quality_libraries(text[]);
DROP FUNCTION IF EXISTS public.playback_quality_rank(text);
ALTER TABLE public.media_item_libraries
    DROP COLUMN IF EXISTS movie_2160p_libraries,
    DROP COLUMN IF EXISTS movie_1080p_libraries;
