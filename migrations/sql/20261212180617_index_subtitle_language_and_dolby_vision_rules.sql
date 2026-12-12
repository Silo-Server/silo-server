-- +goose NO TRANSACTION
-- +goose Up
-- A smart collection's subtitle_language and dolby_vision rules read every
-- file's sidecar list (external_subtitles) or video tracks (video_tracks)
-- through a per-file jsonb_array_elements unnest, which no index serves: on a
-- library of 1.5M files each such rule took 7-9 s, and the collections list
-- counts every smart collection on each load. The two functions below hold
-- those unnests, so the two indexes can serve them.
-- catalog.subtitleLanguagePredicate and catalog.dolbyVisionPredicate render the
-- expressions these indexes hold, and change with them.
--
-- A sidecar file's language is what the rule always compared: LOWER of the
-- element's "language", empty when absent. A value that is not a JSON array
-- reads as no elements; without that guard one such row (the scanner's tests
-- write '{}') would fail CREATE INDEX and so the whole migration. The bodies
-- use only pg_catalog objects, so they need no SET search_path, which would add
-- a setting save and restore to each of 1.5M evaluations.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.jsonb_sidecar_subtitle_language_codes(tracks jsonb)
RETURNS text[] LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT array_agg(LOWER(COALESCE(elem->>'language', '')))
  FROM jsonb_array_elements(CASE WHEN jsonb_typeof(tracks) = 'array' THEN tracks ELSE '[]'::jsonb END) AS elem
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.jsonb_tracks_have_dolby_vision(tracks jsonb)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(bool_or(NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL), false)
  FROM jsonb_array_elements(CASE WHEN jsonb_typeof(tracks) = 'array' THEN tracks ELSE '[]'::jsonb END) AS vt
$$;
-- +goose StatementEnd

-- The sidecar languages joined to the embedded ones, so one containment test
-- covers a file. The index has no WHERE clause on purpose: PostgreSQL takes no
-- statistics from a partial index's expression, so the planner would price a
-- common language at its default 0.005 selectivity and drive common-language
-- rules from the index.
--
-- CONCURRENTLY avoids blocking media_files writes during the build; it cannot
-- run inside a transaction, hence the NO TRANSACTION annotation above. Each
-- index is dropped first so a retry after a failed build, which leaves an
-- invalid index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_subtitle_lang_all_gin;
CREATE INDEX CONCURRENTLY idx_media_files_subtitle_lang_all_gin ON public.media_files
  USING gin ((subtitle_language_codes || public.jsonb_sidecar_subtitle_language_codes(external_subtitles)));

-- Active Dolby Vision files only (about 55k of 1.5M). A rule that wants a file
-- that is not Dolby Vision cannot use it and checks each title's files.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_active_dolby_vision;
CREATE INDEX CONCURRENTLY idx_media_files_active_dolby_vision ON public.media_files (content_id)
  WHERE missing_since IS NULL AND public.jsonb_tracks_have_dolby_vision(video_tracks) IS TRUE;

-- PostgreSQL never reads statistics for a bare boolean function call and prices
-- it at 0.3333, which would make the planner think a third of all files are
-- Dolby Vision. It does read them for the IS TRUE test the rules render, from
-- the expression statistics below.
CREATE STATISTICS IF NOT EXISTS public.media_files_dolby_vision
  ON (public.jsonb_tracks_have_dolby_vision(video_tracks)) FROM public.media_files;

-- A new expression index and statistics object have no statistics until
-- media_files is analyzed, and autoanalyze can take hours on a table this
-- size. ANALYZE takes the SHARE UPDATE EXCLUSIVE lock, which does not block
-- reads or writes, and runs once per install, after the builds, so a retry
-- after a failed build reaches it too. The same pattern as
-- 20261204132659_index_episode_title_rule.sql.
ANALYZE public.media_files;

-- +goose Down
DROP STATISTICS IF EXISTS public.media_files_dolby_vision;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_active_dolby_vision;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_subtitle_lang_all_gin;
DROP FUNCTION IF EXISTS public.jsonb_tracks_have_dolby_vision(jsonb);
DROP FUNCTION IF EXISTS public.jsonb_sidecar_subtitle_language_codes(jsonb);
