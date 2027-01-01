-- +goose NO TRANSACTION

-- +goose Up
-- People search compared names with their accents and punctuation, so
-- "penelope cruz" found nobody when the credit reads "Penélope Cruz". This is
-- the form it compares instead: accents folded, lowercase, every run of other
-- characters one space, and a space at both ends, so '% cruz%' matches a word
-- that starts with "cruz" wherever it stands in the name.
-- personNameWords in internal/catalog/person_search.go splits names the same way.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.normalize_person_name(input text)
RETURNS text
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
  SELECT ' ' || BTRIM(REGEXP_REPLACE(LOWER(public.fold_search_diacritics(input)), '[^[:alnum:]]+', ' ', 'g')) || ' ';
$$;
-- +goose StatementEnd

-- An index over the expression needs no stored column, so the table is not
-- rewritten, and CONCURRENTLY keeps people writable during the build. A build
-- that failed part way leaves an invalid index under this name, so drop it
-- first and let a retry build it again.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_people_name_normalized_trgm;
CREATE INDEX CONCURRENTLY idx_people_name_normalized_trgm
ON public.people USING gin (public.normalize_person_name(name) public.gin_trgm_ops);

-- PostgreSQL keeps statistics for an indexed expression only from the next
-- ANALYZE, which a catalog that has stopped growing may not reach for months.
ANALYZE public.people;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_people_name_normalized_trgm;
DROP FUNCTION IF EXISTS public.normalize_person_name(text);
