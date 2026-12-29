-- +goose Up
-- Keep episode_serving_files and refresh_spanned_episode_catalog_entries in
-- step with internal/catalog/multi_episode_files.go: multi-episode ranges are
-- named in file order (COALESCE(file_season_number, season_number) /
-- COALESCE(file_episode_number, episode_number)), not display order, and a
-- parked (unlisted) non-fallback episode does not inherit a spanning file when
-- a listed episode holds the same file numbers.
--
-- Deferred constraint triggers reconcile spanned entries at commit time so a
-- shared-file change and an episode renumber/unlisted change in overlapping
-- transactions see each other's committed state without holding series-wide
-- locks while open. Every multi-row refresh acquires episode_catalog_entries
-- locks in ascending (media_folder_id, episode_id) order.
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
    IF TG_OP = 'DELETE' THEN
        old_direct_ep := OLD.episode_id;
        old_direct_folder := OLD.media_folder_id;
        IF OLD.episode_id IS NOT NULL AND OLD.multi_episode_end > OLD.multi_episode_start THEN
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
        IF OLD.episode_id IS NOT NULL AND OLD.multi_episode_end > OLD.multi_episode_start THEN
            old_span_ep := OLD.episode_id;
            old_span_folder := OLD.media_folder_id;
            old_span_start := OLD.multi_episode_start;
            old_span_end := OLD.multi_episode_end;
        END IF;
        IF NEW.episode_id IS NOT NULL AND NEW.multi_episode_end > NEW.multi_episode_start THEN
            new_span_ep := NEW.episode_id;
            new_span_folder := NEW.media_folder_id;
            new_span_start := NEW.multi_episode_start;
            new_span_end := NEW.multi_episode_end;
        END IF;
    ELSE
        new_direct_ep := NEW.episode_id;
        new_direct_folder := NEW.media_folder_id;
        IF NEW.episode_id IS NOT NULL AND NEW.multi_episode_end > NEW.multi_episode_start THEN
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

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_media_files_span_deferred_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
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
    IF TG_OP IN ('DELETE', 'UPDATE') AND OLD.episode_id IS NOT NULL AND OLD.multi_episode_end > OLD.multi_episode_start THEN
        old_span_ep := OLD.episode_id;
        old_span_folder := OLD.media_folder_id;
        old_span_start := OLD.multi_episode_start;
        old_span_end := OLD.multi_episode_end;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') AND NEW.episode_id IS NOT NULL AND NEW.multi_episode_end > NEW.multi_episode_start THEN
        new_span_ep := NEW.episode_id;
        new_span_folder := NEW.media_folder_id;
        new_span_start := NEW.multi_episode_start;
        new_span_end := NEW.multi_episode_end;
    END IF;

    FOR rec IN
        SELECT DISTINCT target.episode_id, target.media_folder_id
        FROM (
            SELECT covered.content_id AS episode_id, old_span_folder AS media_folder_id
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

    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_insert ON public.media_files;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_media_files_span_deferred_insert
AFTER INSERT ON public.media_files
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
WHEN (NEW.episode_id IS NOT NULL AND NEW.multi_episode_end > NEW.multi_episode_start)
EXECUTE FUNCTION public.episode_catalog_entries_media_files_span_deferred_trigger();

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_delete ON public.media_files;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_media_files_span_deferred_delete
AFTER DELETE ON public.media_files
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
WHEN (OLD.episode_id IS NOT NULL AND OLD.multi_episode_end > OLD.multi_episode_start)
EXECUTE FUNCTION public.episode_catalog_entries_media_files_span_deferred_trigger();

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_update ON public.media_files;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_media_files_span_deferred_update
AFTER UPDATE ON public.media_files
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
WHEN (
    (OLD.multi_episode_end > OLD.multi_episode_start OR NEW.multi_episode_end > NEW.multi_episode_start) AND (
        OLD.episode_id IS DISTINCT FROM NEW.episode_id OR
        OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id OR
        OLD.missing_since IS DISTINCT FROM NEW.missing_since OR
        OLD.resolution IS DISTINCT FROM NEW.resolution OR
        OLD.bitrate IS DISTINCT FROM NEW.bitrate OR
        OLD.hdr IS DISTINCT FROM NEW.hdr OR
        OLD.video_tracks IS DISTINCT FROM NEW.video_tracks OR
        OLD.external_subtitles IS DISTINCT FROM NEW.external_subtitles OR
        OLD.audio_language_codes IS DISTINCT FROM NEW.audio_language_codes OR
        OLD.subtitle_language_codes IS DISTINCT FROM NEW.subtitle_language_codes OR
        OLD.multi_episode_start IS DISTINCT FROM NEW.multi_episode_start OR
        OLD.multi_episode_end IS DISTINCT FROM NEW.multi_episode_end
    )
)
EXECUTE FUNCTION public.episode_catalog_entries_media_files_span_deferred_trigger();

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
        old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
        old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
        -- Refresh both later episodes that could have been spanned by a
        -- multi-episode file anchored on OLD (whose FK ON DELETE SET NULL clears
        -- media_files.episode_id after OLD is already gone from episodes) and
        -- parked siblings previously shadowed by a listed OLD, in ascending
        -- (media_folder_id, episode_id) lock order.
        FOR rec IN
            SELECT DISTINCT el.episode_id, el.media_folder_id
            FROM public.episodes e
            JOIN public.episode_libraries el ON el.episode_id = e.content_id
            WHERE e.series_id = OLD.series_id
              AND COALESCE(e.file_season_number, e.season_number) = old_file_season
              AND (
                  COALESCE(e.file_episode_number, e.episode_number)
                      BETWEEN old_file_episode + 1 AND old_file_episode + 10
                  OR (NOT OLD.unlisted
                      AND e.unlisted
                      AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                      AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
              )
            ORDER BY el.media_folder_id, el.episode_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END LOOP;
        RETURN OLD;
    END IF;

    new_file_season := COALESCE(NEW.file_season_number, NEW.season_number);
    new_file_episode := COALESCE(NEW.file_episode_number, NEW.episode_number);

    IF TG_OP = 'UPDATE' THEN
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
    END IF;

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
            WHERE TG_OP = 'UPDATE'
              AND file_place_changed
              AND mf.episode_id = NEW.content_id
              AND mf.multi_episode_end > mf.multi_episode_start
            UNION ALL
            SELECT el.episode_id, el.media_folder_id
            FROM public.episodes e
            JOIN public.episode_libraries el ON el.episode_id = e.content_id
            WHERE ((TG_OP = 'INSERT' AND NOT NEW.unlisted)
                   OR (TG_OP = 'UPDATE' AND (file_place_changed OR unlisted_toggled)))
              AND e.content_id <> NEW.content_id
              AND e.unlisted
              AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
              AND (
                  (NOT NEW.unlisted
                   AND e.series_id = NEW.series_id
                   AND COALESCE(e.file_season_number, e.season_number) = new_file_season
                   AND COALESCE(e.file_episode_number, e.episode_number) = new_file_episode)
                  OR (TG_OP = 'UPDATE' AND NOT old_unlisted
                      AND e.series_id = old_series_id
                      AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                      AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
              )
        ) target
        ORDER BY target.media_folder_id, target.episode_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;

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

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_span_deferred_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_series_id text := NULL;
    old_unlisted boolean := true;
    old_file_season integer := NULL;
    old_file_episode integer := NULL;
    new_file_season integer;
    new_file_episode integer;
    file_place_changed boolean := false;
    unlisted_toggled boolean := false;
    rec record;
BEGIN
    IF TG_OP = 'DELETE' THEN
        old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
        old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
        FOR rec IN
            SELECT DISTINCT el.episode_id, el.media_folder_id
            FROM public.episodes e
            JOIN public.episode_libraries el ON el.episode_id = e.content_id
            WHERE e.series_id = OLD.series_id
              AND COALESCE(e.file_season_number, e.season_number) = old_file_season
              AND (
                  COALESCE(e.file_episode_number, e.episode_number)
                      BETWEEN old_file_episode + 1 AND old_file_episode + 10
                  OR (NOT OLD.unlisted
                      AND e.unlisted
                      AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                      AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
              )
            ORDER BY el.media_folder_id, el.episode_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
        END LOOP;
        RETURN NULL;
    END IF;

    new_file_season := COALESCE(NEW.file_season_number, NEW.season_number);
    new_file_episode := COALESCE(NEW.file_episode_number, NEW.episode_number);
    IF TG_OP = 'UPDATE' THEN
        old_series_id := OLD.series_id;
        old_unlisted := OLD.unlisted;
        old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
        old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
        file_place_changed := ROW(NEW.series_id, new_file_season, new_file_episode)
            IS DISTINCT FROM ROW(old_series_id, old_file_season, old_file_episode);
        unlisted_toggled := old_unlisted IS DISTINCT FROM NEW.unlisted;
    END IF;

    -- Skip work on INSERT when no multi-episode file exists in the series and
    -- the new episode's catalog entry has no file-derived attributes to clear.
    -- On UPDATE, the trigger WHEN clause already filters to file-place or
    -- unlisted/metadata_source changes, so always reconcile (including when an
    -- overlapping transaction just deleted or shrank the series's last
    -- multi-episode file).
    IF TG_OP = 'INSERT' AND NOT EXISTS (
        SELECT 1
        FROM public.episodes fe
        JOIN public.media_files mf ON mf.episode_id = fe.content_id
        WHERE mf.multi_episode_end > mf.multi_episode_start
          AND fe.series_id = NEW.series_id
    ) AND NOT EXISTS (
        SELECT 1
        FROM public.episode_catalog_entries ece
        WHERE ece.episode_id = NEW.content_id
          AND (
              ece.max_resolution_rank IS NOT NULL
              OR ece.max_bitrate IS NOT NULL
              OR ece.min_bitrate IS NOT NULL
              OR ece.has_hdr
              OR ece.has_non_hdr
              OR ece.has_dolby_vision
              OR ece.has_non_dolby_vision
              OR cardinality(ece.resolution_codes) > 0
              OR cardinality(ece.audio_language_codes) > 0
              OR cardinality(ece.subtitle_language_codes) > 0
          )
    ) THEN
        RETURN NULL;
    END IF;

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
            WHERE TG_OP = 'UPDATE'
              AND file_place_changed
              AND mf.episode_id = NEW.content_id
              AND mf.multi_episode_end > mf.multi_episode_start
            UNION ALL
            SELECT el.episode_id, el.media_folder_id
            FROM public.episodes e
            JOIN public.episode_libraries el ON el.episode_id = e.content_id
            WHERE ((TG_OP = 'INSERT' AND NOT NEW.unlisted)
                   OR (TG_OP = 'UPDATE' AND (file_place_changed OR unlisted_toggled)))
              AND e.content_id <> NEW.content_id
              AND e.unlisted
              AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
              AND (
                  (NOT NEW.unlisted
                   AND e.series_id = NEW.series_id
                   AND COALESCE(e.file_season_number, e.season_number) = new_file_season
                   AND COALESCE(e.file_episode_number, e.episode_number) = new_file_episode)
                  OR (TG_OP = 'UPDATE' AND NOT old_unlisted
                      AND e.series_id = old_series_id
                      AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                      AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
              )
        ) target
        ORDER BY target.media_folder_id, target.episode_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;

    RETURN NULL;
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

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_insert ON public.episodes;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_episodes_span_deferred_insert
AFTER INSERT ON public.episodes
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_span_deferred_trigger();

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_update ON public.episodes;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_episodes_span_deferred_update
AFTER UPDATE ON public.episodes
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
WHEN (
    OLD.series_id IS DISTINCT FROM NEW.series_id OR
    COALESCE(OLD.file_season_number, OLD.season_number) IS DISTINCT FROM COALESCE(NEW.file_season_number, NEW.season_number) OR
    COALESCE(OLD.file_episode_number, OLD.episode_number) IS DISTINCT FROM COALESCE(NEW.file_episode_number, NEW.episode_number) OR
    OLD.unlisted IS DISTINCT FROM NEW.unlisted OR
    OLD.metadata_source IS DISTINCT FROM NEW.metadata_source
)
EXECUTE FUNCTION public.episode_catalog_entries_episodes_span_deferred_trigger();

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_delete ON public.episodes;
CREATE CONSTRAINT TRIGGER trg_episode_catalog_entries_episodes_span_deferred_delete
AFTER DELETE ON public.episodes
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.episode_catalog_entries_episodes_span_deferred_trigger();
-- +goose StatementEnd

-- Recompute catalog entries for episodes of series that combine multi-episode
-- files with alternate file numbering or unlisted rows, where display
-- numbering previously disagreed with file numbering.
-- +goose StatementBegin
DO $$
DECLARE
    rec record;
BEGIN
    FOR rec IN
        SELECT el.episode_id, el.media_folder_id
        FROM public.episode_libraries el
        JOIN public.episodes e ON e.content_id = el.episode_id
        WHERE EXISTS (
            SELECT 1
            FROM public.media_files mf
            WHERE mf.content_id = e.series_id
              AND mf.episode_id IS NOT NULL
              AND mf.missing_since IS NULL
              AND mf.multi_episode_end > mf.multi_episode_start
        )
        AND EXISTS (
            SELECT 1
            FROM public.episodes alt
            WHERE alt.series_id = e.series_id
              AND (alt.file_season_number IS NOT NULL
                   OR alt.file_episode_number IS NOT NULL
                   OR alt.unlisted)
        )
        ORDER BY el.media_folder_id, el.episode_id
    LOOP
        PERFORM public.refresh_episode_catalog_entry(rec.episode_id, rec.media_folder_id);
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores the prior display-order functions and triggers; already-backfilled
-- episode_catalog_entries values remain until their next refresh.
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_delete ON public.episodes;
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_update ON public.episodes;
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_episodes_span_deferred_insert ON public.episodes;
DROP FUNCTION IF EXISTS public.episode_catalog_entries_episodes_span_deferred_trigger();

DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_update ON public.media_files;
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_delete ON public.media_files;
DROP TRIGGER IF EXISTS trg_episode_catalog_entries_media_files_span_deferred_insert ON public.media_files;
DROP FUNCTION IF EXISTS public.episode_catalog_entries_media_files_span_deferred_trigger();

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
-- +goose StatementEnd
