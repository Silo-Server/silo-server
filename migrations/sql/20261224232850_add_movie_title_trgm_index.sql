-- +goose NO TRANSACTION
-- +goose Up
-- Box set search matches movie titles by substring (lower(title) LIKE
-- '%term%'), which read the title of every box set movie. This index finds the
-- matching ones. It is on lower(title), not title_normalized, whose folded
-- accents, numbers and punctuation would match other titles. Only movies are in
-- box sets, so it leaves the other types out.
--
-- CONCURRENTLY keeps media_items writable during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. A build that
-- failed part way leaves an invalid index under this name, so drop it first
-- and let a retry build it again.
CREATE EXTENSION IF NOT EXISTS pg_trgm;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_movie_title_trgm;
CREATE INDEX CONCURRENTLY idx_media_items_movie_title_trgm
ON public.media_items USING gin (lower(title) public.gin_trgm_ops)
WHERE type = 'movie';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_movie_title_trgm;
