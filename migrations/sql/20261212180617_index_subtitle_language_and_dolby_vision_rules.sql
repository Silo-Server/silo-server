-- +goose NO TRANSACTION
-- +goose Up
-- The collections list counts smart matches on every request. Index the
-- sidecar languages so the subtitle rule can avoid unnesting every file.
-- Non-array metadata counts as empty. A malformed language can exceed the
-- size of a GIN key and block both upgrades and imports. Keep the byte limit
-- in sync with QueryBuilder.subtitleLanguagePredicate, which compares longer
-- values inline. No stored metadata is truncated.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.jsonb_sidecar_subtitle_language_codes(tracks jsonb)
RETURNS text[] LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
  SELECT array_agg(code)
  FROM (
    SELECT LOWER(COALESCE(elem->>'language', '')) AS code
    FROM jsonb_array_elements(CASE WHEN jsonb_typeof(tracks) = 'array' THEN tracks ELSE '[]'::jsonb END) AS elem
  ) AS languages
  WHERE octet_length(code) <= 512
$$;
-- +goose StatementEnd

-- The sidecar languages joined to the embedded ones, so one containment test
-- covers a file. The index has no WHERE clause on purpose: PostgreSQL takes no
-- statistics from a partial index's expression, so the planner would price a
-- common language at its default 0.005 selectivity and drive common-language
-- rules from the index.
--
-- CONCURRENTLY avoids blocking media_files writes during the build; it cannot
-- run inside a transaction, hence the NO TRANSACTION annotation above. The
-- index is dropped first so a retry after a failed build, which leaves an
-- invalid index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_subtitle_lang_all_gin;
CREATE INDEX CONCURRENTLY idx_media_files_subtitle_lang_all_gin ON public.media_files
  USING gin ((subtitle_language_codes || public.jsonb_sidecar_subtitle_language_codes(external_subtitles)));

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_subtitle_lang_all_gin;
DROP FUNCTION IF EXISTS public.jsonb_sidecar_subtitle_language_codes(jsonb);
