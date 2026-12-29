-- +goose Up
-- Take a fresh snapshot for the backfill after draining writers, even
-- when the database default would keep the lock loop's first snapshot.
SET TRANSACTION ISOLATION LEVEL READ COMMITTED;

-- A trigger can be inside the old refresh before it takes its first entry
-- lock. Drain writes to all four trigger sources before locking the entries
-- so the backfill sees their commits. Scans touch the sources in different
-- orders. On contention the exception block releases the whole partial set
-- before retrying. Report only lock acquisition failures as SL723 so
-- startup can leave the optimization pending without hiding DDL errors.
-- +goose StatementBegin
DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
    deadline timestamptz := clock_timestamp() + interval '1 second';
BEGIN
    LOOP
        BEGIN
            SET LOCAL lock_timeout = '100ms';
            LOCK TABLE public.media_files, public.episodes, public.media_items IN SHARE MODE;
            LOCK TABLE public.episode_libraries IN SHARE ROW EXCLUSIVE MODE;
            LOCK TABLE public.episode_catalog_entries IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF clock_timestamp() >= deadline THEN
                RAISE EXCEPTION 'episode catalog tables are busy' USING ERRCODE = 'SL723';
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', previous_timeout, true);
END;
$$;
-- +goose StatementEnd

-- Cursor pages rank only present files linked to the episode itself, including
-- zero bitrates. The existing maxima include files spanning the episode from
-- an earlier one and ignore nonpositive bitrates. Keep those for filters and
-- offset pages. Compute both pairs under the same entry lock and file scan.
-- Most entries already have both keys. Only store overrides where they
-- differ, to avoid rewriting every entry and all its indexes on upgrade.
-- Both overrides can be NULL for an episode served only by a spanned file.
ALTER TABLE public.episode_catalog_entries
    ADD COLUMN file_sort_override boolean NOT NULL DEFAULT false,
    ADD COLUMN direct_resolution_rank integer,
    ADD COLUMN direct_bitrate integer;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entry(p_episode_id text, p_media_folder_id integer)
RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    src record;
    locked boolean;
BEGIN
    IF p_episode_id IS NULL OR p_media_folder_id IS NULL THEN
        RETURN;
    END IF;

    -- Each pass locks the entry, then reads every input and writes. Each
    -- write to an input (episode, series, file, or membership) refreshes this
    -- entry in its own transaction, so the lock makes a refresh wait for one
    -- in flight and then read what it committed.
    LOOP
        PERFORM 1
        FROM public.episode_catalog_entries
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
        FOR NO KEY UPDATE;
        locked := FOUND;

        IF NOT locked THEN
            -- A file edit and a restore can each miss the other's commit.
            -- Either one may have a fixed snapshot, so even a READ COMMITTED
            -- writer must publish a row version. A lock alone would let the
            -- stale transaction commit instead of failing with 40001.
            UPDATE public.episodes SET updated_at = updated_at WHERE content_id = p_episode_id;
            IF EXISTS (SELECT 1 FROM public.episode_catalog_entries
                       WHERE media_folder_id = p_media_folder_id AND episode_id = p_episode_id) THEN
                CONTINUE;
            END IF;
        END IF;

        SELECT
            e.series_id,
            LOWER(COALESCE(NULLIF(BTRIM(e.sort_title), ''), NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text)) AS sort_key,
            COALESCE(NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text) AS title,
            el.first_seen_at AS added_at,
            e.air_date AS episode_air_date,
            COALESCE(si.year, EXTRACT(YEAR FROM e.air_date)::integer, 0) AS year,
            COALESCE(si.genres, '{}'::text[]) AS genres,
            COALESCE(si.studios, '{}'::text[]) AS studios,
            COALESCE(si.networks, '{}'::text[]) AS networks,
            COALESCE(si.countries, '{}'::text[]) AS countries,
            COALESCE(si.original_language, '') AS original_language,
            COALESCE(si.content_rating, '') AS content_rating,
            LOWER(COALESCE(NULLIF(BTRIM(si.content_rating), ''), '~~~~')) AS content_rating_label,
            si.content_rating_age,
            si.advisory_age,
            COALESCE(NULLIF(BTRIM(si.status), ''), 'matched') AS status,
            COALESCE(NULLIF(e.runtime, 0), COALESCE(si.runtime, 0)) AS runtime,
            e.rating_imdb,
            e.rating_tmdb,
            ROW(stats.direct_resolution_rank, stats.direct_bitrate) IS DISTINCT FROM
                ROW(stats.max_resolution_rank, stats.max_bitrate) AS file_sort_override,
            stats.direct_resolution_rank,
            stats.direct_bitrate,
            stats.max_resolution_rank,
            COALESCE(stats.resolution_codes, '{}'::text[]) AS resolution_codes,
            stats.max_bitrate,
            stats.min_bitrate,
            COALESCE(stats.has_hdr, false) AS has_hdr,
            COALESCE(stats.has_non_hdr, false) AS has_non_hdr,
            COALESCE(stats.has_dolby_vision, false) AS has_dolby_vision,
            COALESCE(stats.has_non_dolby_vision, false) AS has_non_dolby_vision,
            COALESCE(stats.audio_language_codes, '{}'::text[]) AS audio_language_codes,
            COALESCE(stats.subtitle_language_codes, '{}'::text[]) AS subtitle_language_codes,
            e.created_at AS episode_created_at
        INTO src
        FROM public.episode_libraries el
        JOIN public.episodes e ON e.content_id = el.episode_id
        JOIN public.media_items si ON si.content_id = e.series_id
        LEFT JOIN LATERAL (
            SELECT
                MAX(public.episode_catalog_resolution_rank(mf.resolution)) FILTER (WHERE mf.episode_id = e.content_id) AS direct_resolution_rank,
                MAX(mf.bitrate) FILTER (WHERE mf.episode_id = e.content_id) AS direct_bitrate,
                MAX(public.episode_catalog_resolution_rank(mf.resolution)) AS max_resolution_rank,
                ARRAY(
                    SELECT DISTINCT code
                    FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_res
                    CROSS JOIN LATERAL (
                        SELECT public.episode_catalog_normalized_resolution(mf_res.resolution) AS code
                    ) normalized
                    WHERE normalized.code IS NOT NULL
                    ORDER BY code
                ) AS resolution_codes,
                MAX(mf.bitrate) FILTER (WHERE mf.bitrate IS NOT NULL AND mf.bitrate > 0) AS max_bitrate,
                MIN(mf.bitrate) FILTER (WHERE mf.bitrate IS NOT NULL AND mf.bitrate > 0) AS min_bitrate,
                BOOL_OR(mf.hdr IS TRUE) AS has_hdr,
                BOOL_OR(mf.hdr IS FALSE) AS has_non_hdr,
                BOOL_OR(EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
                    WHERE NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL
                )) AS has_dolby_vision,
                BOOL_OR(NOT EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
                    WHERE NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL
                )) AS has_non_dolby_vision,
                ARRAY(
                    SELECT DISTINCT LOWER(NULLIF(BTRIM(lang), ''))
                    FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_audio
                    CROSS JOIN LATERAL UNNEST(COALESCE(mf_audio.audio_language_codes, '{}'::text[])) AS lang
                    WHERE NULLIF(BTRIM(lang), '') IS NOT NULL
                    ORDER BY LOWER(NULLIF(BTRIM(lang), ''))
                ) AS audio_language_codes,
                ARRAY(
                    SELECT DISTINCT lang_code
                    FROM (
                        SELECT LOWER(NULLIF(BTRIM(lang), '')) AS lang_code
                        FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_sub
                        CROSS JOIN LATERAL UNNEST(COALESCE(mf_sub.subtitle_language_codes, '{}'::text[])) AS lang
                        UNION
                        SELECT LOWER(NULLIF(BTRIM(track->>'language'), '')) AS lang_code
                        FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_ext
                        CROSS JOIN LATERAL jsonb_array_elements(COALESCE(mf_ext.external_subtitles, '[]'::jsonb)) AS track
                    ) subtitle_codes
                    WHERE lang_code IS NOT NULL
                    ORDER BY lang_code
                ) AS subtitle_language_codes
            FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf
        ) stats ON TRUE
        WHERE el.episode_id = p_episode_id
          AND el.media_folder_id = p_media_folder_id;

        -- Delete only the entry locked above. One that appeared since belongs
        -- to a membership this pass's read was too early to see.
        IF NOT FOUND THEN
            IF locked THEN
                DELETE FROM public.episode_catalog_entries
                WHERE episode_id = p_episode_id
                  AND media_folder_id = p_media_folder_id;
            END IF;
            RETURN;
        END IF;

        IF NOT src.file_sort_override THEN
            src.direct_resolution_rank := NULL;
            src.direct_bitrate := NULL;
        END IF;

        -- Update an existing entry in place, and only when a stored value changed:
        -- rewriting an unchanged entry still writes a new row version and an entry
        -- in each of its indexes. Missing search documents still get rebuilt by the
        -- BEFORE UPDATE trigger. An upsert fires the BEFORE INSERT trigger, which
        -- rebuilds both search documents before ON CONFLICT discards them. The
        -- two ROW comparisons must list every column the UPDATE assigns.
        UPDATE public.episode_catalog_entries SET
            series_id = src.series_id,
            sort_key = src.sort_key,
            title = src.title,
            added_at = src.added_at,
            episode_air_date = src.episode_air_date,
            year = src.year,
            genres = src.genres,
            studios = src.studios,
            networks = src.networks,
            countries = src.countries,
            original_language = src.original_language,
            content_rating = src.content_rating,
            content_rating_label = src.content_rating_label,
            content_rating_age = src.content_rating_age,
            advisory_age = src.advisory_age,
            status = src.status,
            runtime = src.runtime,
            rating_imdb = src.rating_imdb,
            rating_tmdb = src.rating_tmdb,
            file_sort_override = src.file_sort_override,
            direct_resolution_rank = src.direct_resolution_rank,
            direct_bitrate = src.direct_bitrate,
            max_resolution_rank = src.max_resolution_rank,
            resolution_codes = src.resolution_codes,
            max_bitrate = src.max_bitrate,
            min_bitrate = src.min_bitrate,
            has_hdr = src.has_hdr,
            has_non_hdr = src.has_non_hdr,
            has_dolby_vision = src.has_dolby_vision,
            has_non_dolby_vision = src.has_non_dolby_vision,
            audio_language_codes = src.audio_language_codes,
            subtitle_language_codes = src.subtitle_language_codes,
            episode_created_at = src.episode_created_at,
            updated_at = NOW()
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
          AND (ROW(series_id, sort_key, title, added_at, episode_air_date, year, genres,
                  studios, networks, countries, original_language, content_rating,
                  content_rating_label, content_rating_age, advisory_age, status,
                  runtime, rating_imdb, rating_tmdb, file_sort_override,
                  direct_resolution_rank, direct_bitrate, max_resolution_rank,
                  resolution_codes, max_bitrate, min_bitrate, has_hdr, has_non_hdr,
                  has_dolby_vision, has_non_dolby_vision, audio_language_codes,
                  subtitle_language_codes, episode_created_at)
              IS DISTINCT FROM ROW(src.series_id, src.sort_key, src.title, src.added_at,
                  src.episode_air_date, src.year, src.genres, src.studios, src.networks,
                  src.countries, src.original_language, src.content_rating,
                  src.content_rating_label, src.content_rating_age, src.advisory_age,
                  src.status, src.runtime, src.rating_imdb, src.rating_tmdb,
                  src.file_sort_override, src.direct_resolution_rank, src.direct_bitrate,
                  src.max_resolution_rank, src.resolution_codes, src.max_bitrate,
                  src.min_bitrate, src.has_hdr, src.has_non_hdr, src.has_dolby_vision,
                  src.has_non_dolby_vision, src.audio_language_codes,
                  src.subtitle_language_codes, src.episode_created_at)
            OR search_title_normalized IS NULL
            OR search_title_vector IS NULL
            OR search_overview_vector IS NULL);
        EXIT WHEN FOUND;

        -- The entry already holds these values.
        PERFORM 1
        FROM public.episode_catalog_entries
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
          AND ROW(series_id, sort_key, title, added_at, episode_air_date, year, genres,
                  studios, networks, countries, original_language, content_rating,
                  content_rating_label, content_rating_age, advisory_age, status,
                  runtime, rating_imdb, rating_tmdb, file_sort_override,
                  direct_resolution_rank, direct_bitrate, max_resolution_rank,
                  resolution_codes, max_bitrate, min_bitrate, has_hdr, has_non_hdr,
                  has_dolby_vision, has_non_dolby_vision, audio_language_codes,
                  subtitle_language_codes, episode_created_at)
              IS NOT DISTINCT FROM ROW(src.series_id, src.sort_key, src.title, src.added_at,
                  src.episode_air_date, src.year, src.genres, src.studios, src.networks,
                  src.countries, src.original_language, src.content_rating,
                  src.content_rating_label, src.content_rating_age, src.advisory_age,
                  src.status, src.runtime, src.rating_imdb, src.rating_tmdb,
                  src.file_sort_override, src.direct_resolution_rank, src.direct_bitrate,
                  src.max_resolution_rank, src.resolution_codes, src.max_bitrate,
                  src.min_bitrate, src.has_hdr, src.has_non_hdr, src.has_dolby_vision,
                  src.has_non_dolby_vision, src.audio_language_codes,
                  src.subtitle_language_codes, src.episode_created_at);
        EXIT WHEN FOUND;

        INSERT INTO public.episode_catalog_entries (
            media_folder_id,
            episode_id,
            series_id,
            sort_key,
            title,
            added_at,
            episode_air_date,
            year,
            genres,
            studios,
            networks,
            countries,
            original_language,
            content_rating,
            content_rating_label,
            content_rating_age,
            advisory_age,
            status,
            runtime,
            rating_imdb,
            rating_tmdb,
            file_sort_override,
            direct_resolution_rank,
            direct_bitrate,
            max_resolution_rank,
            resolution_codes,
            max_bitrate,
            min_bitrate,
            has_hdr,
            has_non_hdr,
            has_dolby_vision,
            has_non_dolby_vision,
            audio_language_codes,
            subtitle_language_codes,
            episode_created_at,
            updated_at
        ) VALUES (
            p_media_folder_id,
            p_episode_id,
            src.series_id,
            src.sort_key,
            src.title,
            src.added_at,
            src.episode_air_date,
            src.year,
            src.genres,
            src.studios,
            src.networks,
            src.countries,
            src.original_language,
            src.content_rating,
            src.content_rating_label,
            src.content_rating_age,
            src.advisory_age,
            src.status,
            src.runtime,
            src.rating_imdb,
            src.rating_tmdb,
            src.file_sort_override,
            src.direct_resolution_rank,
            src.direct_bitrate,
            src.max_resolution_rank,
            src.resolution_codes,
            src.max_bitrate,
            src.min_bitrate,
            src.has_hdr,
            src.has_non_hdr,
            src.has_dolby_vision,
            src.has_non_dolby_vision,
            src.audio_language_codes,
            src.subtitle_language_codes,
            src.episode_created_at,
            NOW()
        )
        ON CONFLICT (media_folder_id, episode_id) DO NOTHING;
        EXIT WHEN FOUND;
    END LOOP;
END;
$$;
-- +goose StatementEnd

-- Reserve the episode before competing for the membership's unique key.
-- A file writer can already hold the episode and insert the same link later
-- in its transaction. Waiting for it after INSERT would deadlock.
-- +goose StatementBegin
CREATE FUNCTION public.reserve_episode_catalog_link() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    held_ids bigint[];
    busy_file bigint;
    waiting boolean;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.episode_catalog_entries
                   WHERE media_folder_id = NEW.media_folder_id AND episode_id = NEW.episode_id) THEN
        -- The first-seen trigger clears every held date after insertion.
        SELECT array_agg(id ORDER BY id) INTO held_ids FROM public.media_files
        WHERE episode_id = NEW.episode_id AND media_folder_id = NEW.media_folder_id
          AND held_episode_first_seen_at IS NOT NULL;

        IF held_ids IS NULL THEN
            PERFORM 1 FROM public.episodes WHERE content_id = NEW.episode_id FOR NO KEY UPDATE;
            RETURN NEW;
        END IF;

        -- A file editor may also insert this link. Never wait for its file
        -- while holding another file or the episode. On contention the
        -- exception block releases this attempt's locks. Wait only for the
        -- busy row on the next pass, then try the whole set again.
        LOOP
            BEGIN
                waiting := true;
                IF busy_file IS NULL THEN
                    PERFORM 1 FROM public.episodes WHERE content_id = NEW.episode_id FOR NO KEY UPDATE;
                    waiting := false;
                ELSE
                    PERFORM 1 FROM public.media_files WHERE id = busy_file FOR NO KEY UPDATE;
                    waiting := false;
                    busy_file := NULL;
                    PERFORM 1 FROM public.episodes WHERE content_id = NEW.episode_id FOR NO KEY UPDATE NOWAIT;
                END IF;
                FOREACH busy_file IN ARRAY held_ids LOOP
                    PERFORM 1 FROM public.media_files WHERE id = busy_file FOR NO KEY UPDATE NOWAIT;
                END LOOP;
                EXIT;
            EXCEPTION WHEN lock_not_available THEN
                -- Respect lock_timeout on a blocking wait.
                IF waiting THEN RAISE; END IF;
            END;
        END LOOP;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER episode_catalog_reserve_link BEFORE INSERT ON public.episode_libraries
FOR EACH ROW EXECUTE FUNCTION public.reserve_episode_catalog_link();

-- A concurrent series edit enumerates only committed memberships. Lock
-- parents after the entire batch of episodes, in the same order as the
-- series air-date update. Only then take the refresh's input snapshot.
-- +goose StatementBegin
CREATE FUNCTION public.refresh_new_episode_catalog_links() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM public.media_items si
    WHERE si.content_id IN (
        SELECT e.series_id FROM new_links n JOIN public.episodes e ON e.content_id = n.episode_id
    )
    ORDER BY si.content_id FOR NO KEY UPDATE;

    -- A series edit with an older snapshot cannot enumerate the new
    -- membership. Publish a parent version so that edit has to retry.
    UPDATE public.media_items SET updated_at = updated_at
    WHERE content_id IN (
        SELECT e.series_id FROM new_links n JOIN public.episodes e ON e.content_id = n.episode_id
    );

    PERFORM public.refresh_episode_catalog_entry(n.episode_id, n.media_folder_id)
    FROM new_links n;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE OR REPLACE TRIGGER trg_episode_catalog_entries_episode_libraries AFTER UPDATE OR DELETE ON public.episode_libraries
FOR EACH ROW EXECUTE FUNCTION public.episode_catalog_entries_episode_libraries_trigger();
CREATE TRIGGER episode_catalog_new_links AFTER INSERT ON public.episode_libraries
REFERENCING NEW TABLE AS new_links FOR EACH STATEMENT EXECUTE FUNCTION public.refresh_new_episode_catalog_links();

-- Before this migration a membership restored alongside a metadata edit
-- could keep the old title, series or filters. Refresh only mismatches
-- before the cursor starts relying on those columns.
SELECT public.refresh_episode_catalog_entry(c.episode_id, c.media_folder_id)
FROM public.episode_catalog_entries c
JOIN public.episodes e ON e.content_id = c.episode_id
JOIN public.media_items si ON si.content_id = e.series_id
WHERE ROW(c.series_id, c.sort_key, c.episode_air_date, c.episode_created_at, c.rating_imdb,
          c.year, c.genres, c.studios, c.networks, c.countries, c.original_language,
          c.content_rating, c.content_rating_age, c.advisory_age, c.status)
      IS DISTINCT FROM
      ROW(e.series_id,
          LOWER(COALESCE(NULLIF(BTRIM(e.sort_title), ''), NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text)),
          e.air_date, e.created_at, e.rating_imdb,
          COALESCE(si.year, EXTRACT(YEAR FROM e.air_date)::integer, 0),
          COALESCE(si.genres, '{}'::text[]), COALESCE(si.studios, '{}'::text[]),
          COALESCE(si.networks, '{}'::text[]), COALESCE(si.countries, '{}'::text[]),
          COALESCE(si.original_language, ''), COALESCE(si.content_rating, ''),
          si.content_rating_age, si.advisory_age, COALESCE(NULLIF(BTRIM(si.status), ''), 'matched'));

WITH files AS (
    SELECT media_folder_id, episode_id,
           MAX(public.episode_catalog_resolution_rank(resolution)) AS rank,
           MAX(bitrate) AS bitrate
    FROM public.media_files
    WHERE missing_since IS NULL AND episode_id IS NOT NULL
    GROUP BY media_folder_id, episode_id
), overrides AS (
    SELECT media_folder_id, episode_id, files.rank, files.bitrate
    FROM public.episode_catalog_entries ece
    LEFT JOIN files USING (media_folder_id, episode_id)
    WHERE ROW(files.rank, files.bitrate) IS DISTINCT FROM ROW(ece.max_resolution_rank, ece.max_bitrate)
)
UPDATE public.episode_catalog_entries ece
SET file_sort_override = true,
    direct_resolution_rank = o.rank,
    direct_bitrate = o.bitrate
FROM overrides o
WHERE ece.media_folder_id = o.media_folder_id AND ece.episode_id = o.episode_id;

-- Both directions break ties by ascending title and ID. Normalize just
-- the leading key so each continuation is a single ascending row comparison.
-- Widen before negating INT_MIN. NULL sorts after every possible result,
-- including -INT_MIN, in either direction.
-- +goose StatementBegin
CREATE FUNCTION public.episode_catalog_file_order(value integer, reverse_order boolean)
RETURNS bigint LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT COALESCE(CASE WHEN reverse_order THEN -value::bigint ELSE value::bigint END, 2147483649)
$$;
-- +goose StatementEnd

-- +goose Down
-- Drain the same writers before removing columns their refresh can use.
-- +goose StatementBegin
DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
BEGIN
    LOOP
        BEGIN
            SET LOCAL lock_timeout = '100ms';
            LOCK TABLE public.media_files, public.episodes, public.episode_libraries, public.media_items IN SHARE MODE;
            LOCK TABLE public.episode_catalog_entries IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', previous_timeout, true);
END;
$$;
-- +goose StatementEnd

DROP TRIGGER episode_catalog_new_links ON public.episode_libraries;
DROP TRIGGER episode_catalog_reserve_link ON public.episode_libraries;
DROP FUNCTION public.refresh_new_episode_catalog_links();
DROP FUNCTION public.reserve_episode_catalog_link();
CREATE OR REPLACE TRIGGER trg_episode_catalog_entries_episode_libraries AFTER INSERT OR UPDATE OR DELETE ON public.episode_libraries
FOR EACH ROW EXECUTE FUNCTION public.episode_catalog_entries_episode_libraries_trigger();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.refresh_episode_catalog_entry(p_episode_id text, p_media_folder_id integer)
RETURNS void
LANGUAGE plpgsql
AS $$
DECLARE
    src record;
    locked boolean;
BEGIN
    IF p_episode_id IS NULL OR p_media_folder_id IS NULL THEN
        RETURN;
    END IF;

    -- Each pass locks the entry, then reads every input and writes. Each
    -- write to an input (episode, series, file, or membership) refreshes this
    -- entry in its own transaction, so the lock makes a refresh wait for one
    -- in flight and then read what it committed. A missing entry has no row to
    -- lock: when another session inserts it first, the INSERT below conflicts
    -- and the pass starts over with the lock.
    LOOP
        PERFORM 1
        FROM public.episode_catalog_entries
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
        FOR NO KEY UPDATE;
        locked := FOUND;

        SELECT
            e.series_id,
            LOWER(COALESCE(NULLIF(BTRIM(e.sort_title), ''), NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text)) AS sort_key,
            COALESCE(NULLIF(BTRIM(e.title), ''), 'Episode ' || e.episode_number::text) AS title,
            el.first_seen_at AS added_at,
            e.air_date AS episode_air_date,
            COALESCE(si.year, EXTRACT(YEAR FROM e.air_date)::integer, 0) AS year,
            COALESCE(si.genres, '{}'::text[]) AS genres,
            COALESCE(si.studios, '{}'::text[]) AS studios,
            COALESCE(si.networks, '{}'::text[]) AS networks,
            COALESCE(si.countries, '{}'::text[]) AS countries,
            COALESCE(si.original_language, '') AS original_language,
            COALESCE(si.content_rating, '') AS content_rating,
            LOWER(COALESCE(NULLIF(BTRIM(si.content_rating), ''), '~~~~')) AS content_rating_label,
            si.content_rating_age,
            si.advisory_age,
            COALESCE(NULLIF(BTRIM(si.status), ''), 'matched') AS status,
            COALESCE(NULLIF(e.runtime, 0), COALESCE(si.runtime, 0)) AS runtime,
            e.rating_imdb,
            e.rating_tmdb,
            stats.max_resolution_rank,
            COALESCE(stats.resolution_codes, '{}'::text[]) AS resolution_codes,
            stats.max_bitrate,
            stats.min_bitrate,
            COALESCE(stats.has_hdr, false) AS has_hdr,
            COALESCE(stats.has_non_hdr, false) AS has_non_hdr,
            COALESCE(stats.has_dolby_vision, false) AS has_dolby_vision,
            COALESCE(stats.has_non_dolby_vision, false) AS has_non_dolby_vision,
            COALESCE(stats.audio_language_codes, '{}'::text[]) AS audio_language_codes,
            COALESCE(stats.subtitle_language_codes, '{}'::text[]) AS subtitle_language_codes,
            e.created_at AS episode_created_at
        INTO src
        FROM public.episode_libraries el
        JOIN public.episodes e ON e.content_id = el.episode_id
        JOIN public.media_items si ON si.content_id = e.series_id
        LEFT JOIN LATERAL (
            SELECT
                MAX(public.episode_catalog_resolution_rank(mf.resolution)) AS max_resolution_rank,
                ARRAY(
                    SELECT DISTINCT code
                    FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_res
                    CROSS JOIN LATERAL (
                        SELECT public.episode_catalog_normalized_resolution(mf_res.resolution) AS code
                    ) normalized
                    WHERE normalized.code IS NOT NULL
                    ORDER BY code
                ) AS resolution_codes,
                MAX(mf.bitrate) FILTER (WHERE mf.bitrate IS NOT NULL AND mf.bitrate > 0) AS max_bitrate,
                MIN(mf.bitrate) FILTER (WHERE mf.bitrate IS NOT NULL AND mf.bitrate > 0) AS min_bitrate,
                BOOL_OR(mf.hdr IS TRUE) AS has_hdr,
                BOOL_OR(mf.hdr IS FALSE) AS has_non_hdr,
                BOOL_OR(EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
                    WHERE NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL
                )) AS has_dolby_vision,
                BOOL_OR(NOT EXISTS (
                    SELECT 1
                    FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
                    WHERE NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL
                )) AS has_non_dolby_vision,
                ARRAY(
                    SELECT DISTINCT LOWER(NULLIF(BTRIM(lang), ''))
                    FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_audio
                    CROSS JOIN LATERAL UNNEST(COALESCE(mf_audio.audio_language_codes, '{}'::text[])) AS lang
                    WHERE NULLIF(BTRIM(lang), '') IS NOT NULL
                    ORDER BY LOWER(NULLIF(BTRIM(lang), ''))
                ) AS audio_language_codes,
                ARRAY(
                    SELECT DISTINCT lang_code
                    FROM (
                        SELECT LOWER(NULLIF(BTRIM(lang), '')) AS lang_code
                        FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_sub
                        CROSS JOIN LATERAL UNNEST(COALESCE(mf_sub.subtitle_language_codes, '{}'::text[])) AS lang
                        UNION
                        SELECT LOWER(NULLIF(BTRIM(track->>'language'), '')) AS lang_code
                        FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf_ext
                        CROSS JOIN LATERAL jsonb_array_elements(COALESCE(mf_ext.external_subtitles, '[]'::jsonb)) AS track
                    ) subtitle_codes
                    WHERE lang_code IS NOT NULL
                    ORDER BY lang_code
                ) AS subtitle_language_codes
            FROM public.episode_serving_files(e.content_id, el.media_folder_id) mf
        ) stats ON TRUE
        WHERE el.episode_id = p_episode_id
          AND el.media_folder_id = p_media_folder_id;

        -- Delete only the entry locked above. One that appeared since belongs
        -- to a membership this pass's read was too early to see.
        IF NOT FOUND THEN
            IF locked THEN
                DELETE FROM public.episode_catalog_entries
                WHERE episode_id = p_episode_id
                  AND media_folder_id = p_media_folder_id;
            END IF;
            RETURN;
        END IF;

        -- Update an existing entry in place, and only when a stored value changed:
        -- rewriting an unchanged entry still writes a new row version and an entry
        -- in each of its indexes. Missing search documents still get rebuilt by the
        -- BEFORE UPDATE trigger. An upsert fires the BEFORE INSERT trigger, which
        -- rebuilds both search documents before ON CONFLICT discards them. The
        -- two ROW comparisons must list every column the UPDATE assigns.
        UPDATE public.episode_catalog_entries SET
            series_id = src.series_id,
            sort_key = src.sort_key,
            title = src.title,
            added_at = src.added_at,
            episode_air_date = src.episode_air_date,
            year = src.year,
            genres = src.genres,
            studios = src.studios,
            networks = src.networks,
            countries = src.countries,
            original_language = src.original_language,
            content_rating = src.content_rating,
            content_rating_label = src.content_rating_label,
            content_rating_age = src.content_rating_age,
            advisory_age = src.advisory_age,
            status = src.status,
            runtime = src.runtime,
            rating_imdb = src.rating_imdb,
            rating_tmdb = src.rating_tmdb,
            max_resolution_rank = src.max_resolution_rank,
            resolution_codes = src.resolution_codes,
            max_bitrate = src.max_bitrate,
            min_bitrate = src.min_bitrate,
            has_hdr = src.has_hdr,
            has_non_hdr = src.has_non_hdr,
            has_dolby_vision = src.has_dolby_vision,
            has_non_dolby_vision = src.has_non_dolby_vision,
            audio_language_codes = src.audio_language_codes,
            subtitle_language_codes = src.subtitle_language_codes,
            episode_created_at = src.episode_created_at,
            updated_at = NOW()
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
          AND (ROW(series_id, sort_key, title, added_at, episode_air_date, year, genres,
                  studios, networks, countries, original_language, content_rating,
                  content_rating_label, content_rating_age, advisory_age, status,
                  runtime, rating_imdb, rating_tmdb, max_resolution_rank,
                  resolution_codes, max_bitrate, min_bitrate, has_hdr, has_non_hdr,
                  has_dolby_vision, has_non_dolby_vision, audio_language_codes,
                  subtitle_language_codes, episode_created_at)
              IS DISTINCT FROM ROW(src.series_id, src.sort_key, src.title, src.added_at,
                  src.episode_air_date, src.year, src.genres, src.studios, src.networks,
                  src.countries, src.original_language, src.content_rating,
                  src.content_rating_label, src.content_rating_age, src.advisory_age,
                  src.status, src.runtime, src.rating_imdb, src.rating_tmdb,
                  src.max_resolution_rank, src.resolution_codes, src.max_bitrate,
                  src.min_bitrate, src.has_hdr, src.has_non_hdr, src.has_dolby_vision,
                  src.has_non_dolby_vision, src.audio_language_codes,
                  src.subtitle_language_codes, src.episode_created_at)
            OR search_title_normalized IS NULL
            OR search_title_vector IS NULL
            OR search_overview_vector IS NULL);
        EXIT WHEN FOUND;

        -- The entry already holds these values.
        PERFORM 1
        FROM public.episode_catalog_entries
        WHERE media_folder_id = p_media_folder_id
          AND episode_id = p_episode_id
          AND ROW(series_id, sort_key, title, added_at, episode_air_date, year, genres,
                  studios, networks, countries, original_language, content_rating,
                  content_rating_label, content_rating_age, advisory_age, status,
                  runtime, rating_imdb, rating_tmdb, max_resolution_rank,
                  resolution_codes, max_bitrate, min_bitrate, has_hdr, has_non_hdr,
                  has_dolby_vision, has_non_dolby_vision, audio_language_codes,
                  subtitle_language_codes, episode_created_at)
              IS NOT DISTINCT FROM ROW(src.series_id, src.sort_key, src.title, src.added_at,
                  src.episode_air_date, src.year, src.genres, src.studios, src.networks,
                  src.countries, src.original_language, src.content_rating,
                  src.content_rating_label, src.content_rating_age, src.advisory_age,
                  src.status, src.runtime, src.rating_imdb, src.rating_tmdb,
                  src.max_resolution_rank, src.resolution_codes, src.max_bitrate,
                  src.min_bitrate, src.has_hdr, src.has_non_hdr, src.has_dolby_vision,
                  src.has_non_dolby_vision, src.audio_language_codes,
                  src.subtitle_language_codes, src.episode_created_at);
        EXIT WHEN FOUND;

        INSERT INTO public.episode_catalog_entries (
            media_folder_id,
            episode_id,
            series_id,
            sort_key,
            title,
            added_at,
            episode_air_date,
            year,
            genres,
            studios,
            networks,
            countries,
            original_language,
            content_rating,
            content_rating_label,
            content_rating_age,
            advisory_age,
            status,
            runtime,
            rating_imdb,
            rating_tmdb,
            max_resolution_rank,
            resolution_codes,
            max_bitrate,
            min_bitrate,
            has_hdr,
            has_non_hdr,
            has_dolby_vision,
            has_non_dolby_vision,
            audio_language_codes,
            subtitle_language_codes,
            episode_created_at,
            updated_at
        ) VALUES (
            p_media_folder_id,
            p_episode_id,
            src.series_id,
            src.sort_key,
            src.title,
            src.added_at,
            src.episode_air_date,
            src.year,
            src.genres,
            src.studios,
            src.networks,
            src.countries,
            src.original_language,
            src.content_rating,
            src.content_rating_label,
            src.content_rating_age,
            src.advisory_age,
            src.status,
            src.runtime,
            src.rating_imdb,
            src.rating_tmdb,
            src.max_resolution_rank,
            src.resolution_codes,
            src.max_bitrate,
            src.min_bitrate,
            src.has_hdr,
            src.has_non_hdr,
            src.has_dolby_vision,
            src.has_non_dolby_vision,
            src.audio_language_codes,
            src.subtitle_language_codes,
            src.episode_created_at,
            NOW()
        )
        ON CONFLICT (media_folder_id, episode_id) DO NOTHING;
        EXIT WHEN FOUND;
    END LOOP;
END;
$$;
-- +goose StatementEnd

ALTER TABLE public.episode_catalog_entries
    DROP COLUMN file_sort_override,
    DROP COLUMN direct_resolution_rank,
    DROP COLUMN direct_bitrate;

DROP FUNCTION public.episode_catalog_file_order(integer, boolean);
