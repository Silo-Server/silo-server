-- +goose Up
-- The language a description is written in when it is not the row's
-- default_metadata_language: a refresh that finds no text in that language
-- stores the fallback or original language's text instead. Empty means the
-- row's language, which is also what rows stored before this column read as,
-- since the language of their text was never recorded. A manual or full library
-- refresh writes the text again and records it; a scheduled one skips text that
-- is already stored.
--
-- Constant defaults are catalog-only changes and rewrite no row. Each ALTER
-- needs a brief ACCESS EXCLUSIVE lock. Waiting for it behind a long reader
-- would queue every later read of the table, so the wait is bounded: past a
-- minute the migration rolls back and the next start tries again.
SET LOCAL lock_timeout = '1min';

ALTER TABLE public.media_items
    ADD COLUMN overview_language text NOT NULL DEFAULT '',
    ADD COLUMN tagline_language text NOT NULL DEFAULT '';
ALTER TABLE public.seasons
    ADD COLUMN overview_language text NOT NULL DEFAULT '';
ALTER TABLE public.episodes
    ADD COLUMN overview_language text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE public.episodes
    DROP COLUMN IF EXISTS overview_language;
ALTER TABLE public.seasons
    DROP COLUMN IF EXISTS overview_language;
ALTER TABLE public.media_items
    DROP COLUMN IF EXISTS overview_language,
    DROP COLUMN IF EXISTS tagline_language;
