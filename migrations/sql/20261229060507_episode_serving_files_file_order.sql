-- +goose Up
-- Keep episode_serving_files and refresh_spanned_episode_catalog_entries in
-- step with internal/catalog/multi_episode_files.go: multi-episode ranges are
-- named in file order (COALESCE(file_season_number, season_number) /
-- COALESCE(file_episode_number, episode_number)), not display order, and a
-- parked (unlisted) non-fallback episode does not inherit a spanning file when
-- a listed episode holds the same file numbers.
--
-- Partial indexes over multi-episode anchors and parked episodes keep ordinary
-- series inserts, updates, and deletes free of table scans or neighbor
-- refreshes. A BEFORE DELETE trigger on episodes unlinks only multi-episode
-- files anchored on the deleted episode while its row is still visible so
-- trg_episode_catalog_entries_media_files_update clears spanned entries cleanly.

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
    episode_id text
);

CREATE INDEX IF NOT EXISTS idx_episode_catalog_span_reconcile_folder
    ON public.episode_catalog_span_reconcile (media_folder_id, id);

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
                 BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                     AND COALESCE(first.file_episode_number, first.episode_number) + 10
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
            PERFORM public.refresh_episode_catalog_entry(OLD.episode_id, OLD.media_folder_id);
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

    -- Refresh direct and spanned targets in ascending (media_folder_id, episode_id)
    -- order so concurrent refreshes never take entry locks in opposite orders.
    FOR rec IN
        SELECT DISTINCT target.episode_id, target.media_folder_id
        FROM (
            SELECT old_direct_ep AS episode_id, old_direct_folder AS media_folder_id
            WHERE old_direct_ep IS NOT NULL AND old_direct_folder IS NOT NULL
            UNION ALL
            SELECT new_direct_ep, new_direct_folder
            WHERE new_direct_ep IS NOT NULL AND new_direct_folder IS NOT NULL
            UNION ALL
            SELECT covered.content_id, old_span_folder
            FROM public.episodes first
            JOIN public.episodes covered ON covered.series_id = first.series_id
                 AND COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                         AND COALESCE(first.file_episode_number, first.episode_number) + 10
                 AND COALESCE(covered.file_episode_number, covered.episode_number) BETWEEN old_span_start AND old_span_end
            WHERE old_span_ep IS NOT NULL
              AND old_span_folder IS NOT NULL
              AND first.content_id = old_span_ep
            UNION ALL
            SELECT covered.content_id, new_span_folder
            FROM public.episodes first
            JOIN public.episodes covered ON covered.series_id = first.series_id
                 AND COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                         AND COALESCE(first.file_episode_number, first.episode_number) + 10
                 AND COALESCE(covered.file_episode_number, covered.episode_number) BETWEEN new_span_start AND new_span_end
            WHERE new_span_ep IS NOT NULL
              AND new_span_folder IS NOT NULL
              AND first.content_id = new_span_ep
        ) target
        ORDER BY target.media_folder_id, target.episode_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;

    -- Record an uncontended post-commit marker so a reader sorting by cached
    -- resolution/bitrate reconciles any overlapping COMMIT write skew once.
    INSERT INTO public.episode_catalog_span_reconcile (media_folder_id, series_id)
    SELECT DISTINCT s.media_folder_id, e.series_id
    FROM (
        SELECT old_span_ep AS episode_id, old_span_folder AS media_folder_id
        WHERE old_span_ep IS NOT NULL AND old_span_folder IS NOT NULL
        UNION ALL
        SELECT new_span_ep, new_span_folder
        WHERE new_span_ep IS NOT NULL AND new_span_folder IS NOT NULL
    ) s
    JOIN public.episodes e ON e.content_id = s.episode_id;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_before_delete_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Unlink multi-episode files anchored on OLD before OLD disappears from
    -- episodes (instead of letting FK ON DELETE SET NULL run after OLD is gone)
    -- so trg_episode_catalog_entries_media_files_update refreshes spanned rows.
    -- Uses idx_media_files_multi_episode_anchor; ordinary episodes take one
    -- empty index probe.
    IF EXISTS (
        SELECT 1
        FROM public.media_files mf
        WHERE mf.episode_id = OLD.content_id
          AND mf.multi_episode_end > mf.multi_episode_start
    ) THEN
        UPDATE public.media_files
        SET episode_id = NULL
        WHERE episode_id = OLD.content_id
          AND multi_episode_end > multi_episode_start;
    END IF;
    RETURN OLD;
END;
$$;

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_before_delete ON public.episodes;
CREATE TRIGGER trg_episode_catalog_entries_episodes_before_delete
BEFORE DELETE ON public.episodes
FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_before_delete_trigger();

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    catalog_changed boolean;
    overview_changed boolean := false;
    file_place_changed boolean := false;
    unlisted_changed boolean := false;
    unlisted_toggled boolean := false;
    old_series_id text := NULL;
    old_unlisted boolean := true;
    old_file_season integer := NULL;
    old_file_episode integer := NULL;
    new_file_season integer;
    new_file_episode integer;
    rec record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
        -- Uses idx_episodes_parked_file_place; ordinary series with no parked
        -- rows pay one empty index probe and zero neighbor refreshes.
        IF NOT OLD.unlisted THEN
            old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
            old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
            FOR rec IN
                SELECT DISTINCT el.episode_id, el.media_folder_id
                FROM public.episodes e
                JOIN public.episode_libraries el ON el.episode_id = e.content_id
                WHERE e.series_id = OLD.series_id
                  AND e.unlisted
                  AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                  AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                  AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode
                ORDER BY el.media_folder_id, el.episode_id
            LOOP
                PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
            END LOOP;
        END IF;
        RETURN OLD;
    END IF;

    IF TG_OP = 'INSERT' THEN
        PERFORM public.refresh_episode_catalog_entries_for_episode(NEW.content_id);
        -- Uses idx_episodes_parked_file_place; ordinary series with no parked
        -- rows pay one empty index probe.
        IF NOT NEW.unlisted THEN
            new_file_season := COALESCE(NEW.file_season_number, NEW.season_number);
            new_file_episode := COALESCE(NEW.file_episode_number, NEW.episode_number);
            FOR rec IN
                SELECT DISTINCT el.episode_id, el.media_folder_id
                FROM public.episodes e
                JOIN public.episode_libraries el ON el.episode_id = e.content_id
                WHERE e.series_id = NEW.series_id
                  AND e.content_id <> NEW.content_id
                  AND e.unlisted
                  AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                  AND COALESCE(e.file_season_number, e.season_number) = new_file_season
                  AND COALESCE(e.file_episode_number, e.episode_number) = new_file_episode
                ORDER BY el.media_folder_id, el.episode_id
            LOOP
                PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
            END LOOP;
        END IF;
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
    unlisted_changed := ROW(NEW.unlisted, NEW.metadata_source)
        IS DISTINCT FROM ROW(old_unlisted, OLD.metadata_source);
    unlisted_toggled := old_unlisted IS DISTINCT FROM NEW.unlisted;
    catalog_changed := file_place_changed OR unlisted_changed OR
        ROW(NEW.content_id, NEW.title, NEW.sort_title,
            NEW.episode_number, NEW.air_date, NEW.runtime, NEW.rating_imdb,
            NEW.rating_tmdb, NEW.created_at)
        IS DISTINCT FROM ROW(OLD.content_id, OLD.title, OLD.sort_title,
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

    IF NOT (file_place_changed OR unlisted_changed) THEN
        PERFORM public.refresh_episode_catalog_entries_for_episode(NEW.content_id);
    ELSE
        -- Arms 2 and 3 probe idx_media_files_multi_episode_anchor and
        -- idx_episodes_parked_file_place, keeping ordinary renumbers cheap
        -- while refreshing all affected rows in ascending lock order.
        FOR rec IN
            SELECT DISTINCT target.episode_id, target.media_folder_id
            FROM (
                SELECT el.episode_id, el.media_folder_id
                FROM public.episode_libraries el
                WHERE el.episode_id = NEW.content_id
                UNION ALL
                SELECT covered.content_id, mf.media_folder_id
                FROM public.media_files mf
                JOIN public.episodes covered ON (
                    (covered.series_id = old_series_id
                     AND COALESCE(covered.file_season_number, covered.season_number) = old_file_season
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN old_file_episode + 1 AND old_file_episode + 10
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
                    OR
                    (covered.series_id = NEW.series_id
                     AND COALESCE(covered.file_season_number, covered.season_number) = new_file_season
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN new_file_episode + 1 AND new_file_episode + 10
                     AND COALESCE(covered.file_episode_number, covered.episode_number)
                         BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
                )
                WHERE file_place_changed
                  AND mf.episode_id = NEW.content_id
                  AND mf.multi_episode_end > mf.multi_episode_start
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
            ORDER BY target.media_folder_id, target.episode_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END LOOP;

        INSERT INTO public.episode_catalog_span_reconcile (media_folder_id, series_id, episode_id)
        SELECT DISTINCT el.media_folder_id, s.series_id, NEW.content_id
        FROM public.episode_libraries el
        CROSS JOIN (
            SELECT NEW.series_id AS series_id
            UNION
            SELECT old_series_id
            WHERE old_series_id IS DISTINCT FROM NEW.series_id
        ) s
        WHERE el.episode_id = NEW.content_id;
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

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes ON public.episodes;
CREATE TRIGGER trg_episode_catalog_entries_episodes
AFTER INSERT OR UPDATE OF content_id, series_id, title, sort_title, overview,
    season_number, episode_number, file_season_number, file_episode_number,
    unlisted, metadata_source, air_date, runtime, rating_imdb, rating_tmdb, created_at
    OR DELETE
ON public.episodes FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_trigger();

CREATE OR REPLACE FUNCTION public.reconcile_episode_catalog_spans(p_media_folder_id integer)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    dirty_series text[];
    dirty_episodes text[];
    rec record;
BEGIN
    WITH claimed AS (
        SELECT id, series_id, episode_id
        FROM public.episode_catalog_span_reconcile
        WHERE media_folder_id = p_media_folder_id
        ORDER BY id
        FOR UPDATE
    ),
    deleted AS (
        DELETE FROM public.episode_catalog_span_reconcile r
        USING claimed c
        WHERE r.id = c.id
    )
    SELECT
        COALESCE(array_agg(DISTINCT series_id), ARRAY[]::text[]),
        COALESCE(array_agg(DISTINCT episode_id) FILTER (WHERE episode_id IS NOT NULL), ARRAY[]::text[])
    INTO dirty_series, dirty_episodes
    FROM claimed;

    IF array_length(dirty_series, 1) IS NULL AND array_length(dirty_episodes, 1) IS NULL THEN
        RETURN;
    END IF;

    FOR rec IN
        SELECT DISTINCT target_id
        FROM (
            SELECT ep_id AS target_id
            FROM unnest(dirty_episodes) AS ep_id
            UNION
            SELECT covered.content_id AS target_id
            FROM public.media_files mf
            JOIN public.episodes first ON first.content_id = mf.episode_id
            JOIN public.episodes covered ON covered.series_id = first.series_id
                 AND COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                         AND COALESCE(first.file_episode_number, first.episode_number) + 10
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN mf.multi_episode_start AND mf.multi_episode_end
            WHERE mf.media_folder_id = p_media_folder_id
              AND mf.episode_id IS NOT NULL
              AND mf.missing_since IS NULL
              AND mf.multi_episode_end > mf.multi_episode_start
              AND first.series_id = ANY(dirty_series)
            UNION
            SELECT parked.content_id AS target_id
            FROM public.episodes src
            JOIN public.episodes parked
              ON parked.series_id = src.series_id
             AND parked.content_id <> src.content_id
             AND parked.unlisted
             AND parked.metadata_source IS DISTINCT FROM 'scanner_fallback'
             AND COALESCE(parked.file_season_number, parked.season_number) = COALESCE(src.file_season_number, src.season_number)
             AND COALESCE(parked.file_episode_number, parked.episode_number) = COALESCE(src.file_episode_number, src.episode_number)
            WHERE src.content_id = ANY(dirty_episodes)
        ) targets
        ORDER BY target_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.target_id, p_media_folder_id);
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- Recompute catalog entries only for episodes that sit in either the old
-- display span or the new file span of a present multi-episode file where
-- alternate file numbering or parked (unlisted) state could change serving.
-- +goose StatementBegin
DO $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT DISTINCT covered.content_id AS episode_id, mf.media_folder_id
        FROM public.media_files mf
        JOIN public.episodes first ON first.content_id = mf.episode_id
        JOIN public.episodes covered ON covered.series_id = first.series_id
             AND (
                 (covered.season_number = first.season_number
                  AND covered.episode_number BETWEEN first.episode_number + 1 AND first.episode_number + 10
                  AND covered.episode_number BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
                 OR
                 (COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                  AND COALESCE(covered.file_episode_number, covered.episode_number)
                      BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                          AND COALESCE(first.file_episode_number, first.episode_number) + 10
                  AND COALESCE(covered.file_episode_number, covered.episode_number)
                      BETWEEN mf.multi_episode_start AND mf.multi_episode_end)
             )
        JOIN public.episode_libraries el
          ON el.episode_id = covered.content_id
         AND el.media_folder_id = mf.media_folder_id
        WHERE mf.episode_id IS NOT NULL
          AND mf.missing_since IS NULL
          AND mf.multi_episode_end > mf.multi_episode_start
          AND (
              first.file_season_number IS NOT NULL
              OR first.file_episode_number IS NOT NULL
              OR covered.file_season_number IS NOT NULL
              OR covered.file_episode_number IS NOT NULL
              OR covered.unlisted
          )
        ORDER BY mf.media_folder_id, covered.content_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores the prior display-order functions and triggers and drops the
-- span-reconcile table/function, multi-episode/parked helper indexes, and
-- BEFORE DELETE trigger; already-backfilled episode_catalog_entries values
-- remain until their next refresh.
-- +goose StatementBegin
DROP FUNCTION IF EXISTS public.reconcile_episode_catalog_spans(integer);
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

CREATE OR REPLACE FUNCTION public.reconcile_episode_catalog_spans(p_media_folder_id integer)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    dirty_series text[];
    dirty_episodes text[];
    rec record;
BEGIN
    WITH claimed AS (
        SELECT id, series_id, episode_id
        FROM public.episode_catalog_span_reconcile
        WHERE media_folder_id = p_media_folder_id
        ORDER BY id
        FOR UPDATE
    ),
    deleted AS (
        DELETE FROM public.episode_catalog_span_reconcile r
        USING claimed c
        WHERE r.id = c.id
    )
    SELECT
        COALESCE(array_agg(DISTINCT series_id), ARRAY[]::text[]),
        COALESCE(array_agg(DISTINCT episode_id) FILTER (WHERE episode_id IS NOT NULL), ARRAY[]::text[])
    INTO dirty_series, dirty_episodes
    FROM claimed;

    IF array_length(dirty_series, 1) IS NULL AND array_length(dirty_episodes, 1) IS NULL THEN
        RETURN;
    END IF;

    FOR rec IN
        SELECT DISTINCT target_id
        FROM (
            SELECT ep_id AS target_id
            FROM unnest(dirty_episodes) AS ep_id
            UNION
            SELECT covered.content_id AS target_id
            FROM public.media_files mf
            JOIN public.episodes first ON first.content_id = mf.episode_id
            JOIN public.episodes covered ON covered.series_id = first.series_id
                 AND COALESCE(covered.file_season_number, covered.season_number) = COALESCE(first.file_season_number, first.season_number)
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN COALESCE(first.file_episode_number, first.episode_number) + 1
                         AND COALESCE(first.file_episode_number, first.episode_number) + 10
                 AND COALESCE(covered.file_episode_number, covered.episode_number)
                     BETWEEN mf.multi_episode_start AND mf.multi_episode_end
            WHERE mf.media_folder_id = p_media_folder_id
              AND mf.episode_id IS NOT NULL
              AND mf.missing_since IS NULL
              AND mf.multi_episode_end > mf.multi_episode_start
              AND first.series_id = ANY(dirty_series)
            UNION
            SELECT parked.content_id AS target_id
            FROM public.episodes src
            JOIN public.episodes parked
              ON parked.series_id = src.series_id
             AND parked.content_id <> src.content_id
             AND parked.unlisted
             AND parked.metadata_source IS DISTINCT FROM 'scanner_fallback'
             AND COALESCE(parked.file_season_number, parked.season_number) = COALESCE(src.file_season_number, src.season_number)
             AND COALESCE(parked.file_episode_number, parked.episode_number) = COALESCE(src.file_episode_number, src.episode_number)
            WHERE src.content_id = ANY(dirty_episodes)
        ) targets
        ORDER BY target_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.target_id, p_media_folder_id);
    END LOOP;
END;
$$;
-- +goose StatementEnd

DROP INDEX IF EXISTS public.idx_episodes_parked_file_place;
DROP INDEX IF EXISTS public.idx_media_files_folder_multi_episode;
DROP INDEX IF EXISTS public.idx_media_files_multi_episode_anchor;
