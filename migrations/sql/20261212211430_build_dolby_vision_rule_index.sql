-- +goose NO TRANSACTION
-- +goose Up
-- Keep this build separate so a retry never drops the completed subtitle index.
-- The function always returns a boolean, including false for NULL video_tracks.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.jsonb_tracks_have_dolby_vision(tracks jsonb)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(bool_or(NULLIF(BTRIM(vt->>'dolby_vision'), '') IS NOT NULL), false)
  FROM jsonb_array_elements(CASE WHEN jsonb_typeof(tracks) = 'array' THEN tracks ELSE '[]'::jsonb END) AS vt
$$;
-- +goose StatementEnd

-- Only active files with Dolby Vision need an index entry.
-- Drop any invalid index left by an interrupted concurrent build.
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
DROP FUNCTION IF EXISTS public.jsonb_tracks_have_dolby_vision(jsonb);
