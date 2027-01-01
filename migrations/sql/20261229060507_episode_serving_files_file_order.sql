-- +goose Up
-- Index builds can wait for writers using the old triggers. Take a fresh
-- snapshot for the repair so it sees the moves those writers committed.
SET TRANSACTION ISOLATION LEVEL READ COMMITTED;

-- An older numbering writer can move episodes before relinking files.
-- Acquire the index, trigger and foreign key locks before the first DDL,
-- also draining series edits that refresh entries. A short lock timeout
-- rolls back the entire partial set so a writer can finish in either order.
-- This migration is required. Propagate the lock error if retries run out.
-- +goose StatementBegin
DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            SET LOCAL lock_timeout = '100ms';
            LOCK TABLE public.media_files, public.media_items IN SHARE MODE;
            LOCK TABLE public.episodes, public.episode_libraries, public.media_folders IN SHARE ROW EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', previous_timeout, true);
END;
$$;
-- +goose StatementEnd

-- Keep episode_serving_files and refresh_spanned_episode_catalog_entries in
-- step with internal/catalog/multi_episode_files.go: multi-episode ranges are
-- named in file order (COALESCE(file_season_number, season_number) /
-- COALESCE(file_episode_number, episode_number)), not display order, and a
-- parked (unlisted) non-fallback episode does not inherit a spanning file when
-- a listed episode holds the same file numbers.
--
-- Partial indexes over multi-episode anchors and parked episodes keep ordinary
-- series inserts, updates, and deletes free of table scans or neighbor
-- refreshes. Record disappearing spans before the foreign key clears the
-- anchor, then refresh their remaining members after the episode is gone.

CREATE INDEX IF NOT EXISTS idx_media_files_multi_episode_anchor
    ON public.media_files (episode_id, media_folder_id)
    WHERE episode_id IS NOT NULL AND multi_episode_end > multi_episode_start;

CREATE INDEX IF NOT EXISTS idx_media_files_folder_multi_episode
    ON public.media_files (media_folder_id, episode_id)
    WHERE episode_id IS NOT NULL AND missing_since IS NULL AND multi_episode_end > multi_episode_start;

CREATE INDEX IF NOT EXISTS idx_episodes_parked_file_place
    ON public.episodes (
        series_id,
        COALESCE(file_season_number, season_number),
        COALESCE(file_episode_number, episode_number)
    )
    WHERE unlisted AND metadata_source IS DISTINCT FROM 'scanner_fallback';

CREATE TABLE IF NOT EXISTS public.episode_catalog_span_reconcile (
    id bigserial PRIMARY KEY,
    media_folder_id integer NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    series_id text NOT NULL,
    -- Set only when a deleted anchor's range is recorded.
    episode_id text,
    file_season integer NOT NULL,
    span_start integer NOT NULL,
    span_end integer NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_episode_catalog_span_reconcile_folder
    ON public.episode_catalog_span_reconcile (media_folder_id, id);

CREATE INDEX IF NOT EXISTS idx_episode_catalog_span_deleted_anchor
    ON public.episode_catalog_span_reconcile (episode_id)
    WHERE episode_id IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.episode_serving_files(p_episode_id text, p_media_folder_id integer)
RETURNS SETOF public.media_files
LANGUAGE sql STABLE AS $$
    SELECT mf.*
    FROM public.media_files mf
    WHERE mf.episode_id = p_episode_id
      AND mf.media_folder_id = p_media_folder_id
      AND mf.missing_since IS NULL
    UNION ALL
    SELECT mf.*
    FROM public.episodes covered
    JOIN public.episodes first ON first.series_id = covered.series_id
         AND COALESCE(first.file_season_number, first.season_number) = COALESCE(covered.file_season_number, covered.season_number)
         AND COALESCE(first.file_episode_number, first.episode_number)
             BETWEEN COALESCE(covered.file_episode_number, covered.episode_number) - 10
                 AND COALESCE(covered.file_episode_number, covered.episode_number) - 1
    JOIN public.media_files mf ON mf.episode_id = first.content_id
         AND mf.media_folder_id = p_media_folder_id
         AND mf.missing_since IS NULL
         AND mf.multi_episode_end > mf.multi_episode_start
         AND COALESCE(covered.file_episode_number, covered.episode_number)
             BETWEEN mf.multi_episode_start AND mf.multi_episode_end
    WHERE covered.content_id = p_episode_id
      AND NOT EXISTS (
          SELECT 1
          FROM public.episodes listed
          WHERE covered.unlisted
            AND covered.metadata_source IS DISTINCT FROM 'scanner_fallback'
            AND listed.series_id = covered.series_id
            AND listed.content_id <> covered.content_id
            AND NOT listed.unlisted
            AND COALESCE(listed.file_season_number, listed.season_number) = COALESCE(covered.file_season_number, covered.season_number)
            AND COALESCE(listed.file_episode_number, listed.episode_number) = COALESCE(covered.file_episode_number, covered.episode_number)
      )
$$;

CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entries_for_episode(p_episode_id text)
RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT el.episode_id, el.media_folder_id
        FROM public.episode_libraries el
        WHERE el.episode_id = p_episode_id
        ORDER BY el.episode_id, el.media_folder_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entries_for_series(p_series_id text)
RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT el.episode_id, el.media_folder_id
        FROM public.episode_libraries el
        JOIN public.episodes e ON e.content_id = el.episode_id
        WHERE e.series_id = p_series_id
        ORDER BY el.episode_id, el.media_folder_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION public.refresh_spanned_episode_catalog_entries(
    p_episode_id text, p_media_folder_id integer, p_start integer, p_end integer)
RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    covered_id text;
BEGIN
    IF p_episode_id IS NULL OR p_media_folder_id IS NULL OR p_start IS NULL OR p_end IS NULL OR p_end <= p_start THEN
        RETURN;
    END IF;
    FOR covered_id IN
        SELECT covered.content_id
        FROM public.episodes first
        JOIN public.episodes covered ON covered.series_id = first.series_id
             AND COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
             AND COALESCE(covered.file_episode_number, covered.episode_number)
                 BETWEEN COALESCE(first.file_episode_number, first.episode_number)::bigint + 1
                     AND COALESCE(first.file_episode_number, first.episode_number)::bigint + 10
             AND COALESCE(covered.file_episode_number, covered.episode_number) BETWEEN p_start AND p_end
        WHERE first.content_id = p_episode_id
        ORDER BY covered.content_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(covered_id, p_media_folder_id);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_media_files_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_is_multi boolean := false;
    new_is_multi boolean := false;
    old_direct_ep text;
    old_direct_folder integer;
    new_direct_ep text;
    new_direct_folder integer;
    old_span_ep text;
    old_span_folder integer;
    old_span_start integer;
    old_span_end integer;
    new_span_ep text;
    new_span_folder integer;
    new_span_start integer;
    new_span_end integer;
    old_anchor record;
    new_anchor record;
    rec record;
BEGIN
    IF TG_OP IN ('DELETE', 'UPDATE') THEN
        old_is_multi := COALESCE(OLD.episode_id IS NOT NULL AND OLD.multi_episode_end > OLD.multi_episode_start, false);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        new_is_multi := COALESCE(NEW.episode_id IS NOT NULL AND NEW.multi_episode_end > NEW.multi_episode_start, false);
    END IF;

    -- Fast path for ordinary single-episode files: preserve direct refreshes
    -- without building a UNION/ORDER BY target set.
    IF NOT old_is_multi AND NOT new_is_multi THEN
        IF TG_OP = 'DELETE' THEN
            PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
            RETURN OLD;
        END IF;
        IF TG_OP = 'UPDATE' AND
           (OLD.episode_id IS DISTINCT FROM NEW.episode_id OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id) THEN
            IF ROW(OLD.episode_id, OLD.media_folder_id) < ROW(NEW.episode_id, NEW.media_folder_id) THEN
                PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
                PERFORM public.refresh_episode_catalog_entry(NEW.episode_id, NEW.media_folder_id);
            ELSE
                PERFORM public.refresh_episode_catalog_entry(NEW.episode_id, NEW.media_folder_id);
                PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
            END IF;
            RETURN NEW;
        END IF;
        PERFORM public.refresh_episode_catalog_entry(NEW.episode_id, NEW.media_folder_id);
        RETURN NEW;
    END IF;

    IF TG_OP = 'DELETE' THEN
        old_direct_ep := OLD.episode_id;
        old_direct_folder := OLD.media_folder_id;
        IF old_is_multi THEN
            old_span_ep := OLD.episode_id;
            old_span_folder := OLD.media_folder_id;
            old_span_start := OLD.multi_episode_start;
            old_span_end := OLD.multi_episode_end;
        END IF;
    ELSIF TG_OP = 'UPDATE' THEN
        IF OLD.episode_id IS DISTINCT FROM NEW.episode_id OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id THEN
            old_direct_ep := OLD.episode_id;
            old_direct_folder := OLD.media_folder_id;
        END IF;
        new_direct_ep := NEW.episode_id;
        new_direct_folder := NEW.media_folder_id;
        IF old_is_multi THEN
            old_span_ep := OLD.episode_id;
            old_span_folder := OLD.media_folder_id;
            old_span_start := OLD.multi_episode_start;
            old_span_end := OLD.multi_episode_end;
        END IF;
        IF new_is_multi THEN
            new_span_ep := NEW.episode_id;
            new_span_folder := NEW.media_folder_id;
            new_span_start := NEW.multi_episode_start;
            new_span_end := NEW.multi_episode_end;
        END IF;
    ELSE
        new_direct_ep := NEW.episode_id;
        new_direct_folder := NEW.media_folder_id;
        IF new_is_multi THEN
            new_span_ep := NEW.episode_id;
            new_span_folder := NEW.media_folder_id;
            new_span_start := NEW.multi_episode_start;
            new_span_end := NEW.multi_episode_end;
        END IF;
    END IF;

    -- Keep the exact placements used to choose targets. A new scanner link
    -- can refresh a lower-ID sibling, then wait on an anchor being moved by
    -- a numbering pass that could not see the new file.
    SELECT series_id, COALESCE(file_season_number, season_number) AS file_season,
           COALESCE(file_episode_number, episode_number) AS file_episode
    INTO old_anchor
    FROM public.episodes WHERE content_id = old_span_ep;
    SELECT series_id, COALESCE(file_season_number, season_number) AS file_season,
           COALESCE(file_episode_number, episode_number) AS file_episode
    INTO new_anchor
    FROM public.episodes WHERE content_id = new_span_ep;

    -- Match the (episode_id, media_folder_id) lock order of series refreshes.
    FOR rec IN
        SELECT old_direct_ep AS episode_id, old_direct_folder AS media_folder_id
        WHERE old_direct_ep IS NOT NULL AND old_direct_folder IS NOT NULL
        UNION
        SELECT new_direct_ep, new_direct_folder
        WHERE new_direct_ep IS NOT NULL AND new_direct_folder IS NOT NULL
        UNION
        SELECT covered.content_id, s.folder
        FROM (VALUES
            (old_anchor.series_id, old_anchor.file_season, old_anchor.file_episode,
             old_span_folder, old_span_start, old_span_end),
            (new_anchor.series_id, new_anchor.file_season, new_anchor.file_episode,
             new_span_folder, new_span_start, new_span_end)
        ) s(series_id, season, episode, folder, span_start, span_end)
        JOIN public.episodes covered ON covered.series_id = s.series_id
             AND COALESCE(covered.file_season_number, covered.season_number) = s.season
             AND COALESCE(covered.file_episode_number, covered.episode_number)
                 BETWEEN s.episode::bigint + 1 AND s.episode::bigint + 10
             AND COALESCE(covered.file_episode_number, covered.episode_number)
                 BETWEEN s.span_start AND s.span_end
        WHERE s.folder IS NOT NULL
        ORDER BY episode_id, media_folder_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;

    -- Recheck both the ranges refreshed above and the ones visible after
    -- waiting. The anchor may have changed season, series or file number.
    -- Deduplicate unchanged ranges and skip folders being cascade-deleted.
    IF TG_OP IN ('INSERT', 'DELETE') OR
       ROW(OLD.episode_id, OLD.media_folder_id, OLD.missing_since IS NULL,
           OLD.multi_episode_start, OLD.multi_episode_end, OLD.resolution, OLD.bitrate)
       IS DISTINCT FROM
       ROW(NEW.episode_id, NEW.media_folder_id, NEW.missing_since IS NULL,
           NEW.multi_episode_start, NEW.multi_episode_end, NEW.resolution, NEW.bitrate) THEN
        INSERT INTO public.episode_catalog_span_reconcile (
            media_folder_id, series_id, file_season, span_start, span_end
        )
        SELECT DISTINCT s.folder, a.series_id, a.season,
               GREATEST(s.span_start, a.episode::bigint + 1),
               LEAST(s.span_end, a.episode::bigint + 10)
        FROM (VALUES
            (old_span_ep, old_span_folder, old_span_start, old_span_end,
             old_anchor.series_id, old_anchor.file_season, old_anchor.file_episode),
            (new_span_ep, new_span_folder, new_span_start, new_span_end,
             new_anchor.series_id, new_anchor.file_season, new_anchor.file_episode)
        ) s(episode_id, folder, span_start, span_end, series_id, season, episode)
        JOIN public.media_folders f ON f.id = s.folder
        CROSS JOIN LATERAL (
            SELECT s.series_id, s.season, s.episode
            UNION ALL
            SELECT e.series_id, COALESCE(e.file_season_number, e.season_number),
                   COALESCE(e.file_episode_number, e.episode_number)
            FROM public.episodes e WHERE e.content_id = s.episode_id
        ) a
        WHERE a.series_id IS NOT NULL AND a.episode < s.span_end
          AND a.episode::bigint + 10 >= s.span_start;
    END IF;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

-- Whether an episode's stored sort keys differ from the files serving it now.
-- Bulk edits call this per episode, so PL/pgSQL keeps its plan between calls.
-- A connection can plan it while the tables are still empty. Ruling out
-- sequential scans limits the cost of that plan once a first scan fills them.
CREATE FUNCTION public.episode_catalog_entry_stale(p_episode_id text, p_media_folder_id integer)
RETURNS boolean
LANGUAGE plpgsql STABLE SET enable_seqscan = off AS $$
BEGIN
    RETURN NOT EXISTS (
        SELECT 1
        FROM public.episode_catalog_entries ece
        CROSS JOIN LATERAL (
            SELECT MAX(public.episode_catalog_resolution_rank(mf.resolution)) AS max_resolution_rank,
                   MAX(mf.bitrate) FILTER (WHERE mf.bitrate > 0) AS max_bitrate
            FROM public.episode_serving_files(p_episode_id, p_media_folder_id) mf
        ) live
        WHERE ece.media_folder_id = p_media_folder_id
          AND ece.episode_id = p_episode_id
          AND ece.max_resolution_rank IS NOT DISTINCT FROM live.max_resolution_rank
          AND ece.max_bitrate IS NOT DISTINCT FROM live.max_bitrate
    );
END;
$$;

-- Writers share this lock from their commit-time check until they commit. A
-- preview clears markers only while holding it exclusively, so it cannot
-- discard one that a committing writer has not taken into account. Buckets
-- bound the locks held by a transaction that touches many series.
CREATE FUNCTION public.episode_catalog_marker_lock_key(p_series_id text)
RETURNS bigint
LANGUAGE sql IMMUTABLE AS $$
    SELECT 7274000000 + (hashtext(p_series_id) & 255)
$$;

-- Two open transactions cannot see each other's episode, membership or file
-- changes, so either can store a key the other makes wrong. The later commit
-- marks a stored key that differs from its live files. Two overlapping
-- commits can miss each other, so a position in a multi-episode range is
-- always marked, linked or not. Never take entry locks here: a
-- series air-date refresh or a file writer may want them in another order.
CREATE FUNCTION public.mark_episode_position(p_series_id text, p_file_season integer, p_file_episode integer)
RETURNS void
LANGUAGE plpgsql SET enable_seqscan = off AS $$
BEGIN
    -- Unmapped episodes share the sentinel -1 but no parsed file position.
    IF p_file_episode < 0 THEN
        RETURN;
    END IF;
    -- Lock in its own statement, so the check below reads a later snapshot.
    PERFORM pg_advisory_xact_lock_shared(public.episode_catalog_marker_lock_key(p_series_id));
    -- MATERIALIZED and OFFSET 0 fix the join order. Without table statistics
    -- the planner could otherwise check every membership or read every file.
    WITH here AS MATERIALIZED (
        SELECT el.episode_id, el.media_folder_id
        FROM public.episodes e
        JOIN public.episode_libraries el ON el.episode_id = e.content_id
        WHERE e.series_id = p_series_id
          AND COALESCE(e.file_season_number, e.season_number) = p_file_season
          AND COALESCE(e.file_episode_number, e.episode_number) = p_file_episode
    )
    INSERT INTO public.episode_catalog_span_reconcile (
        media_folder_id, series_id, file_season, span_start, span_end
    )
    SELECT m.media_folder_id, p_series_id, p_file_season, p_file_episode, p_file_episode
    FROM (
        SELECT mf.media_folder_id
        FROM public.episodes anchor
        CROSS JOIN LATERAL (
            SELECT span.media_folder_id
            FROM public.media_files span
            WHERE span.episode_id = anchor.content_id
              AND span.multi_episode_end > span.multi_episode_start
              AND p_file_episode BETWEEN span.multi_episode_start AND span.multi_episode_end
            OFFSET 0
        ) mf
        WHERE anchor.series_id = p_series_id
          AND COALESCE(anchor.file_season_number, anchor.season_number) = p_file_season
          AND COALESCE(anchor.file_episode_number, anchor.episode_number)
              BETWEEN p_file_episode - 10 AND p_file_episode - 1
        UNION
        SELECT media_folder_id
        FROM here
        WHERE public.episode_catalog_entry_stale(episode_id, media_folder_id)
    ) m
    JOIN public.media_folders f ON f.id = m.media_folder_id;
END;
$$;

CREATE FUNCTION public.mark_episode_change()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM public.mark_episode_position(OLD.series_id,
            COALESCE(OLD.file_season_number, OLD.season_number),
            COALESCE(OLD.file_episode_number, OLD.episode_number));
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND
        ROW(OLD.series_id, COALESCE(OLD.file_season_number, OLD.season_number),
            COALESCE(OLD.file_episode_number, OLD.episode_number))
        IS DISTINCT FROM
        ROW(NEW.series_id, COALESCE(NEW.file_season_number, NEW.season_number),
            COALESCE(NEW.file_episode_number, NEW.episode_number))) THEN
        PERFORM public.mark_episode_position(NEW.series_id,
            COALESCE(NEW.file_season_number, NEW.season_number),
            COALESCE(NEW.file_episode_number, NEW.episode_number));
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER trg_mark_episode_insert_delete
AFTER INSERT OR DELETE ON public.episodes
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION public.mark_episode_change();

CREATE CONSTRAINT TRIGGER trg_mark_episode_update
AFTER UPDATE OF series_id, season_number, episode_number, file_season_number,
    file_episode_number, unlisted, metadata_source
ON public.episodes
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (ROW(OLD.series_id, COALESCE(OLD.file_season_number, OLD.season_number),
          COALESCE(OLD.file_episode_number, OLD.episode_number), OLD.unlisted,
          OLD.unlisted AND OLD.metadata_source IS DISTINCT FROM 'scanner_fallback')
      IS DISTINCT FROM
      ROW(NEW.series_id, COALESCE(NEW.file_season_number, NEW.season_number),
          COALESCE(NEW.file_episode_number, NEW.episode_number), NEW.unlisted,
          NEW.unlisted AND NEW.metadata_source IS DISTINCT FROM 'scanner_fallback'))
EXECUTE FUNCTION public.mark_episode_change();

-- A scan can link an episode while its position or a file serving it changes.
CREATE FUNCTION public.mark_episode_membership()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM public.mark_episode_position(e.series_id,
        COALESCE(e.file_season_number, e.season_number),
        COALESCE(e.file_episode_number, e.episode_number))
    FROM public.episodes e
    WHERE e.content_id = NEW.episode_id;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER trg_mark_episode_membership
AFTER INSERT ON public.episode_libraries
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION public.mark_episode_membership();

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_before_delete_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Leave unlinking to ON DELETE SET NULL. Doing it here can make the
    -- missing-entry refresh publish a new version of OLD during its own
    -- deletion (27000). Save the range while the link is still visible.
    INSERT INTO public.episode_catalog_span_reconcile (
        media_folder_id, series_id, episode_id, file_season, span_start, span_end
    )
    SELECT DISTINCT mf.media_folder_id, OLD.series_id, OLD.content_id,
           COALESCE(OLD.file_season_number, OLD.season_number),
           GREATEST(mf.multi_episode_start, COALESCE(OLD.file_episode_number, OLD.episode_number)::bigint + 1),
           LEAST(mf.multi_episode_end, COALESCE(OLD.file_episode_number, OLD.episode_number)::bigint + 10)
    FROM public.media_files mf
    JOIN public.media_folders f ON f.id = mf.media_folder_id
    WHERE mf.episode_id = OLD.content_id
      AND mf.multi_episode_end > mf.multi_episode_start
      -- At the largest integer there is no later episode to record.
      AND COALESCE(OLD.file_episode_number, OLD.episode_number) < mf.multi_episode_end
      AND COALESCE(OLD.file_episode_number, OLD.episode_number)::bigint + 10 >= mf.multi_episode_start;

    RETURN OLD;
END;
$$;

CREATE OR REPLACE TRIGGER trg_episode_catalog_entries_episodes_before_delete
BEFORE DELETE ON public.episodes
FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_before_delete_trigger();

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    direct_catalog_changed boolean;
    catalog_changed boolean;
    overview_changed boolean := false;
    file_place_changed boolean := false;
    unlisted_toggled boolean := false;
    parked_changed boolean := false;
    span_state_changed boolean := false;
    old_series_id text := NULL;
    old_unlisted boolean := true;
    old_parked boolean := false;
    new_parked boolean := false;
    old_file_season integer := NULL;
    old_file_episode integer := NULL;
    new_file_season integer;
    new_file_episode integer;
    span_folders integer[];
    span_starts integer[];
    span_ends integer[];
    rec record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
        -- Refresh the disappearing spans in the same order as a file edit.
        FOR rec IN
            SELECT DISTINCT el.episode_id, el.media_folder_id
            FROM public.episode_catalog_span_reconcile m
            JOIN public.episodes e ON e.series_id = m.series_id
                 AND COALESCE(e.file_season_number, e.season_number) = m.file_season
                 AND COALESCE(e.file_episode_number, e.episode_number) BETWEEN m.span_start AND m.span_end
            JOIN public.episode_libraries el ON el.episode_id = e.content_id
                 AND el.media_folder_id = m.media_folder_id
            WHERE m.episode_id = OLD.content_id
            ORDER BY episode_id, media_folder_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END LOOP;
        RETURN OLD;
    END IF;

    IF TG_OP = 'INSERT' THEN
        PERFORM public.refresh_episode_catalog_entries_for_episode(NEW.content_id);
        RETURN NEW;
    END IF;

    -- TG_OP = 'UPDATE'
    new_file_season := COALESCE(NEW.file_season_number, NEW.season_number);
    new_file_episode := COALESCE(NEW.file_episode_number, NEW.episode_number);
    old_series_id := OLD.series_id;
    old_unlisted := OLD.unlisted;
    old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
    old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
    file_place_changed := ROW(NEW.series_id, new_file_season, new_file_episode)
        IS DISTINCT FROM ROW(old_series_id, old_file_season, old_file_episode);
    unlisted_toggled := old_unlisted IS DISTINCT FROM NEW.unlisted;
    old_parked := old_unlisted AND OLD.metadata_source IS DISTINCT FROM 'scanner_fallback';
    new_parked := NEW.unlisted AND NEW.metadata_source IS DISTINCT FROM 'scanner_fallback';
    parked_changed := old_parked IS DISTINCT FROM new_parked;
    span_state_changed := file_place_changed OR unlisted_toggled OR parked_changed;
    direct_catalog_changed :=
        ROW(NEW.content_id, NEW.series_id, NEW.title, NEW.sort_title,
            NEW.episode_number, NEW.air_date, NEW.runtime, NEW.rating_imdb,
            NEW.rating_tmdb, NEW.created_at)
        IS DISTINCT FROM ROW(OLD.content_id, OLD.series_id, OLD.title, OLD.sort_title,
            OLD.episode_number, OLD.air_date, OLD.runtime, OLD.rating_imdb,
            OLD.rating_tmdb, OLD.created_at);
    catalog_changed := span_state_changed OR direct_catalog_changed;
    overview_changed := NEW.overview IS DISTINCT FROM OLD.overview;
    IF NOT catalog_changed THEN
        IF overview_changed THEN
            UPDATE public.episode_catalog_entries
            SET search_overview_vector = to_tsvector('english', COALESCE(NEW.overview, '')),
                updated_at = NOW()
            WHERE episode_id = NEW.content_id;
        END IF;
        RETURN NEW;
    END IF;

    IF NOT span_state_changed THEN
        PERFORM public.refresh_episode_catalog_entries_for_episode(NEW.content_id);
    ELSIF direct_catalog_changed OR file_place_changed THEN
        -- A folder removal can commit while the refresh loop waits on the
        -- anchor, after a lower-ID episode was refreshed with the old file.
        -- Use the same snapshot of the ranges for target selection and the
        -- later repair markers. Keep only the three integers needed per file.
        IF file_place_changed THEN
            SELECT array_agg(media_folder_id ORDER BY id),
                   array_agg(multi_episode_start ORDER BY id),
                   array_agg(multi_episode_end ORDER BY id)
            INTO span_folders, span_starts, span_ends
            FROM public.media_files
            WHERE episode_id = NEW.content_id AND multi_episode_end > multi_episode_start;
        END IF;

        -- Refresh all affected rows in ascending lock order.
        FOR rec IN
            SELECT DISTINCT target.episode_id, target.media_folder_id
            FROM (
                SELECT el.episode_id, el.media_folder_id
                FROM public.episode_libraries el
                WHERE el.episode_id = NEW.content_id
                UNION ALL
                SELECT covered.content_id, mf.folder
                FROM unnest(span_folders, span_starts, span_ends) mf(folder, span_start, span_end)
                CROSS JOIN (VALUES
                    (old_series_id, old_file_season, old_file_episode),
                    (NEW.series_id, new_file_season, new_file_episode)
                ) p(series_id, season, episode)
                JOIN public.episodes covered ON covered.series_id = p.series_id
                     AND COALESCE(covered.file_season_number, covered.season_number) = p.season
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN p.episode::bigint + 1 AND p.episode::bigint + 10
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN mf.span_start AND mf.span_end
                UNION ALL
                SELECT el.episode_id, el.media_folder_id
                FROM public.episodes e
                JOIN public.episode_libraries el ON el.episode_id = e.content_id
                WHERE (file_place_changed OR unlisted_toggled)
                  AND e.content_id <> NEW.content_id
                  AND e.unlisted
                  AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                  AND (
                      (NOT NEW.unlisted
                       AND e.series_id = NEW.series_id
                       AND COALESCE(e.file_season_number, e.season_number) = new_file_season
                       AND COALESCE(e.file_episode_number, e.episode_number) = new_file_episode)
                      OR (NOT old_unlisted
                          AND e.series_id = old_series_id
                          AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                          AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
                  )
            ) target
            ORDER BY target.episode_id, target.media_folder_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END LOOP;

        -- A concurrent link can also become visible during the wait. Mark both
        -- placements for the union of the two file snapshots. The commit-time
        -- check covers this episode and any other at its own positions.
        INSERT INTO public.episode_catalog_span_reconcile (
            media_folder_id, series_id, file_season, span_start, span_end
        )
        SELECT DISTINCT mf.folder, p.series_id, p.season,
               GREATEST(mf.span_start, p.episode::bigint + 1),
               LEAST(mf.span_end, p.episode::bigint + 10)
        FROM (
            SELECT * FROM unnest(span_folders, span_starts, span_ends)
            UNION ALL
            SELECT media_folder_id, multi_episode_start, multi_episode_end
            FROM public.media_files
            WHERE file_place_changed AND episode_id = NEW.content_id
              AND multi_episode_end > multi_episode_start
        ) mf(folder, span_start, span_end)
        CROSS JOIN (VALUES
            (old_series_id, old_file_season, old_file_episode),
            (NEW.series_id, new_file_season, new_file_episode)
        ) p(series_id, season, episode)
        JOIN public.media_folders f ON f.id = mf.folder
        WHERE p.episode < mf.span_end AND p.episode::bigint + 10 >= mf.span_start;
    END IF;

    IF OLD.content_id IS DISTINCT FROM NEW.content_id THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
    END IF;
    IF overview_changed THEN
        UPDATE public.episode_catalog_entries
        SET search_overview_vector = to_tsvector('english', COALESCE(NEW.overview, '')),
            updated_at = NOW()
        WHERE episode_id = NEW.content_id;
    END IF;

    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER trg_episode_catalog_entries_episodes
AFTER INSERT OR UPDATE OF content_id, series_id, title, sort_title, overview,
    season_number, episode_number, file_season_number, file_episode_number,
    unlisted, metadata_source, air_date, runtime, rating_imdb, rating_tmdb, created_at
    OR DELETE
ON public.episodes FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_trigger();
-- +goose StatementEnd

-- An earlier anchor move refreshed only the anchor. Its siblings may have
-- gained coverage (look in today's spans) or lost it (compare stored keys
-- with direct files even for vanished spans). Busy startup can defer the
-- direct-file columns, so compute the comparison in one grouped pass.
-- Check ordinary sort keys only for these candidates. Alternate numbering
-- and parked episodes can also change other file attributes at equal keys.
-- +goose StatementBegin
DO $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        WITH direct AS (
            SELECT episode_id, media_folder_id,
                   MAX(public.episode_catalog_resolution_rank(resolution)) AS rank,
                   MAX(bitrate) FILTER (WHERE bitrate > 0) AS bitrate
            FROM public.media_files
            WHERE episode_id IS NOT NULL AND missing_since IS NULL
            GROUP BY episode_id, media_folder_id
        ), candidates AS (
            SELECT covered.content_id AS episode_id, mf.media_folder_id,
                   first.file_season_number IS NOT NULL
                   OR first.file_episode_number IS NOT NULL
                   OR covered.file_season_number IS NOT NULL
                   OR covered.file_episode_number IS NOT NULL
                   OR covered.unlisted AS placement_changed
            FROM public.media_files mf
            JOIN public.episodes first ON first.content_id = mf.episode_id
            JOIN public.episodes covered ON covered.series_id = first.series_id
                 AND (
                     (covered.season_number = first.season_number
                      AND covered.episode_number BETWEEN first.episode_number::bigint + 1 AND first.episode_number::bigint + 10
                      AND covered.episode_number BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
                     OR
                     (COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                      AND COALESCE(covered.file_episode_number, covered.episode_number)
                          BETWEEN COALESCE(first.file_episode_number, first.episode_number)::bigint + 1
                              AND COALESCE(first.file_episode_number, first.episode_number)::bigint + 10
                      AND COALESCE(covered.file_episode_number, covered.episode_number)
                          BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
                 )
            JOIN public.episode_libraries el
              ON el.episode_id = covered.content_id
             AND el.media_folder_id = mf.media_folder_id
            WHERE mf.episode_id IS NOT NULL
              AND mf.missing_since IS NULL
              AND mf.multi_episode_end > mf.multi_episode_start
            UNION ALL
            SELECT episode_id, media_folder_id, false
            FROM public.episode_catalog_entries c
            LEFT JOIN direct d USING (episode_id, media_folder_id)
            WHERE ROW(c.max_resolution_rank, c.max_bitrate) IS DISTINCT FROM ROW(d.rank, d.bitrate)
        )
        SELECT episode_id, media_folder_id, bool_or(placement_changed) AS rebuild
        FROM candidates
        GROUP BY episode_id, media_folder_id
        ORDER BY episode_id, media_folder_id
    LOOP
        IF rec.rebuild OR public.episode_catalog_entry_stale(rec.episode_id, rec.media_folder_id) THEN
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END IF;
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores the prior display-order functions and triggers and drops the
-- span-reconcile table, multi-episode/parked helper indexes, and BEFORE DELETE
-- trigger; already-backfilled episode_catalog_entries values remain until
-- their next refresh.
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_mark_episode_membership ON public.episode_libraries;
DROP TRIGGER IF EXISTS trg_mark_episode_insert_delete ON public.episodes;
DROP TRIGGER IF EXISTS trg_mark_episode_update ON public.episodes;
DROP FUNCTION IF EXISTS public.mark_episode_membership();
DROP FUNCTION IF EXISTS public.mark_episode_change();
DROP FUNCTION IF EXISTS public.mark_episode_position(text, integer, integer);
DROP FUNCTION IF EXISTS public.episode_catalog_marker_lock_key(text);
DROP FUNCTION IF EXISTS public.episode_catalog_entry_stale(text, integer);
DROP TABLE IF EXISTS public.episode_catalog_span_reconcile;
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_before_delete ON public.episodes;
DROP FUNCTION IF EXISTS public.episode_catalog_entries_episodes_before_delete_trigger();

CREATE OR REPLACE FUNCTION public.episode_serving_files(p_episode_id text, p_media_folder_id integer)
RETURNS SETOF public.media_files
LANGUAGE sql STABLE AS $$
    SELECT mf.*
    FROM public.media_files mf
    WHERE mf.episode_id = p_episode_id
      AND mf.media_folder_id = p_media_folder_id
      AND mf.missing_since IS NULL
    UNION ALL
    SELECT mf.*
    FROM public.episodes covered
    JOIN public.episodes first ON first.series_id = covered.series_id
         AND first.season_number = covered.season_number
         AND first.episode_number BETWEEN covered.episode_number - 10 AND covered.episode_number - 1
    JOIN public.media_files mf ON mf.episode_id = first.content_id
         AND mf.media_folder_id = p_media_folder_id
         AND mf.missing_since IS NULL
         AND mf.multi_episode_end > mf.multi_episode_start
         AND covered.episode_number BETWEEN mf.multi_episode_start AND mf.multi_episode_end
    WHERE covered.content_id = p_episode_id
$$;

CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entries_for_episode(p_episode_id text)
RETURNS void
LANGUAGE sql AS $$
    SELECT public.refresh_episode_catalog_entry(el.episode_id, el.media_folder_id)
    FROM public.episode_libraries el
    WHERE el.episode_id = p_episode_id;
$$;

CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entries_for_series(p_series_id text)
RETURNS void
LANGUAGE sql AS $$
    SELECT public.refresh_episode_catalog_entry(el.episode_id, el.media_folder_id)
    FROM public.episode_libraries el
    JOIN public.episodes e ON e.content_id = el.episode_id
    WHERE e.series_id = p_series_id;
$$;

CREATE OR REPLACE FUNCTION public.refresh_spanned_episode_catalog_entries(
    p_episode_id text, p_media_folder_id integer, p_start integer, p_end integer)
RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    covered_id text;
BEGIN
    IF p_episode_id IS NULL OR p_media_folder_id IS NULL OR p_start IS NULL OR p_end IS NULL OR p_end <= p_start THEN
        RETURN;
    END IF;
    FOR covered_id IN
        SELECT covered.content_id
        FROM public.episodes first
        JOIN public.episodes covered ON covered.series_id = first.series_id
             AND covered.season_number = first.season_number
             AND covered.episode_number BETWEEN first.episode_number + 1 AND first.episode_number + 10
             AND covered.episode_number BETWEEN p_start AND p_end
        WHERE first.content_id = p_episode_id
        ORDER BY covered.content_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(covered_id, p_media_folder_id);
    END LOOP;
END;
$$;

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_media_files_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
        PERFORM public.refresh_spanned_episode_catalog_entries(OLD.episode_id, OLD.media_folder_id, OLD.multi_episode_start, OLD.multi_episode_end);
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND
       (OLD.episode_id IS DISTINCT FROM NEW.episode_id OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id) THEN
        PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
    END IF;
    IF TG_OP = 'UPDATE' THEN
        PERFORM public.refresh_spanned_episode_catalog_entries(OLD.episode_id, OLD.media_folder_id, OLD.multi_episode_start, OLD.multi_episode_end);
    END IF;
    PERFORM public.refresh_episode_catalog_entry(NEW.episode_id, NEW.media_folder_id);
    PERFORM public.refresh_spanned_episode_catalog_entries(NEW.episode_id, NEW.media_folder_id, NEW.multi_episode_start, NEW.multi_episode_end);
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE catalog_changed boolean; overview_changed boolean;
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        catalog_changed := ROW(NEW.content_id, NEW.series_id, NEW.title, NEW.sort_title,
            NEW.episode_number, NEW.air_date, NEW.runtime, NEW.rating_imdb,
            NEW.rating_tmdb, NEW.created_at)
            IS DISTINCT FROM ROW(OLD.content_id, OLD.series_id, OLD.title, OLD.sort_title,
            OLD.episode_number, OLD.air_date, OLD.runtime, OLD.rating_imdb,
            OLD.rating_tmdb, OLD.created_at);
        overview_changed := NEW.overview IS DISTINCT FROM OLD.overview;
        IF NOT catalog_changed THEN
            IF overview_changed THEN
                UPDATE public.episode_catalog_entries
                SET search_overview_vector = to_tsvector('english', COALESCE(NEW.overview, '')),
                    updated_at = NOW()
                WHERE episode_id = NEW.content_id;
            END IF;
            RETURN NEW;
        END IF;
    END IF;
    PERFORM public.refresh_episode_catalog_entries_for_episode(NEW.content_id);
    IF TG_OP = 'UPDATE' AND OLD.content_id IS DISTINCT FROM NEW.content_id THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
    END IF;
    IF TG_OP = 'UPDATE' AND overview_changed THEN
        UPDATE public.episode_catalog_entries
        SET search_overview_vector = to_tsvector('english', COALESCE(NEW.overview, '')),
            updated_at = NOW()
        WHERE episode_id = NEW.content_id;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes ON public.episodes;
CREATE TRIGGER trg_episode_catalog_entries_episodes
AFTER INSERT OR UPDATE OF content_id, series_id, title, sort_title, overview, episode_number,
    air_date, runtime, rating_imdb, rating_tmdb, created_at OR DELETE
ON public.episodes FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_trigger();
-- +goose StatementEnd

DROP INDEX IF EXISTS public.idx_episodes_parked_file_place;
DROP INDEX IF EXISTS public.idx_media_files_folder_multi_episode;
DROP INDEX IF EXISTS public.idx_media_files_multi_episode_anchor;
