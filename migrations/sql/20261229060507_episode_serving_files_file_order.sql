-- +goose Up
-- Keep episode_serving_files and refresh_spanned_episode_catalog_entries in
-- step with internal/catalog/multi_episode_files.go: multi-episode ranges are
-- named in file order (COALESCE(file_season_number, season_number) /
-- COALESCE(file_episode_number, episode_number)), not display order, and a
-- parked (unlisted) non-fallback episode does not inherit a spanning file when
-- a listed episode holds the same file numbers.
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

CREATE OR REPLACE FUNCTION public.episode_catalog_entries_episodes_trigger()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    catalog_changed boolean;
    overview_changed boolean;
    file_place_changed boolean;
    unlisted_changed boolean;
    old_file_season integer;
    old_file_episode integer;
    new_file_season integer;
    new_file_episode integer;
    mf_rec record;
    sibling_id text;
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM public.episode_catalog_entries WHERE episode_id = OLD.content_id;
        old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
        old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
        IF NOT OLD.unlisted THEN
            FOR sibling_id IN
                SELECT e.content_id
                FROM public.episodes e
                WHERE e.series_id = OLD.series_id
                  AND e.unlisted
                  AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
                  AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                  AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode
                  AND EXISTS (SELECT 1 FROM public.episode_libraries el WHERE el.episode_id = e.content_id)
                ORDER BY e.content_id
            LOOP
                PERFORM public.refresh_episode_catalog_entries_for_episode(sibling_id);
            END LOOP;
        END IF;
        RETURN OLD;
    END IF;

    new_file_season := COALESCE(NEW.file_season_number, NEW.season_number);
    new_file_episode := COALESCE(NEW.file_episode_number, NEW.episode_number);

    IF TG_OP = 'UPDATE' THEN
        old_file_season := COALESCE(OLD.file_season_number, OLD.season_number);
        old_file_episode := COALESCE(OLD.file_episode_number, OLD.episode_number);
        file_place_changed := ROW(NEW.series_id, new_file_season, new_file_episode)
            IS DISTINCT FROM ROW(OLD.series_id, old_file_season, old_file_episode);
        unlisted_changed := ROW(NEW.unlisted, NEW.metadata_source)
            IS DISTINCT FROM ROW(OLD.unlisted, OLD.metadata_source);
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

    IF TG_OP = 'UPDATE' AND file_place_changed THEN
        FOR mf_rec IN
            SELECT DISTINCT covered.content_id, mf.media_folder_id
            FROM public.media_files mf
            JOIN public.episodes covered ON (
                (covered.series_id = OLD.series_id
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
            WHERE mf.episode_id = NEW.content_id
              AND mf.multi_episode_end > mf.multi_episode_start
            ORDER BY mf.media_folder_id, covered.content_id
        LOOP
            PERFORM public.refresh_episode_catalog_entry(mf_rec.content_id, mf_rec.media_folder_id);
        END LOOP;
    END IF;

    IF (TG_OP = 'INSERT' AND NOT NEW.unlisted)
       OR (TG_OP = 'UPDATE' AND (file_place_changed OR (OLD.unlisted IS DISTINCT FROM NEW.unlisted))) THEN
        FOR sibling_id IN
            SELECT DISTINCT e.content_id
            FROM public.episodes e
            WHERE e.content_id <> NEW.content_id
              AND e.unlisted
              AND e.metadata_source IS DISTINCT FROM 'scanner_fallback'
              AND (
                  (NOT NEW.unlisted
                   AND e.series_id = NEW.series_id
                   AND COALESCE(e.file_season_number, e.season_number) = new_file_season
                   AND COALESCE(e.file_episode_number, e.episode_number) = new_file_episode)
                  OR (TG_OP = 'UPDATE' AND NOT OLD.unlisted
                      AND e.series_id = OLD.series_id
                      AND COALESCE(e.file_season_number, e.season_number) = old_file_season
                      AND COALESCE(e.file_episode_number, e.episode_number) = old_file_episode)
              )
              AND EXISTS (SELECT 1 FROM public.episode_libraries el WHERE el.episode_id = e.content_id)
            ORDER BY e.content_id
        LOOP
            PERFORM public.refresh_episode_catalog_entries_for_episode(sibling_id);
        END LOOP;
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
