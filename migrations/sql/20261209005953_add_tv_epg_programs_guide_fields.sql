-- +goose NO TRANSACTION

-- +goose Up
-- What a guide document says of a program beyond its titles, kept for live
-- channels' programs: the year, the first airing and repeat flags, a star
-- rating, the people it credits (bounded), the language, the ids other
-- systems give it (for matching, never shown to viewers) and its image's
-- address, encrypted like a guide channel's icon. A scheduled slot leaves
-- them at their defaults. Each is a column with a default, which PostgreSQL
-- adds without rewriting the table. The table is not backed up (the next
-- guide refresh rebuilds it), so the image address never reaches a backup.
--
-- Outside a transaction, so that no step holds tv_epg_programs' ACCESS
-- EXCLUSIVE lock longer than its own catalog change: the year's check is
-- added NOT VALID and validated by a statement of its own, under SHARE
-- UPDATE EXCLUSIVE, while guide reads and writes go on. Each step may run
-- again after an interruption.
ALTER TABLE public.tv_epg_programs
    ADD COLUMN IF NOT EXISTS release_year integer,
    ADD COLUMN IF NOT EXISTS is_premiere boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS previously_shown boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS star_rating text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS credits jsonb NOT NULL DEFAULT '[]',
    ADD COLUMN IF NOT EXISTS language text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS external_ids jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS icon_ciphertext text NOT NULL DEFAULT '';
ALTER TABLE public.tv_epg_programs DROP CONSTRAINT IF EXISTS tv_epg_programs_release_year_check;
ALTER TABLE public.tv_epg_programs ADD CONSTRAINT tv_epg_programs_release_year_check
    CHECK (release_year IS NULL OR release_year BETWEEN 1870 AND 2100) NOT VALID;
ALTER TABLE public.tv_epg_programs VALIDATE CONSTRAINT tv_epg_programs_release_year_check;

-- +goose Down
ALTER TABLE public.tv_epg_programs
    DROP CONSTRAINT IF EXISTS tv_epg_programs_release_year_check,
    DROP COLUMN IF EXISTS icon_ciphertext,
    DROP COLUMN IF EXISTS external_ids,
    DROP COLUMN IF EXISTS language,
    DROP COLUMN IF EXISTS credits,
    DROP COLUMN IF EXISTS star_rating,
    DROP COLUMN IF EXISTS previously_shown,
    DROP COLUMN IF EXISTS is_premiere,
    DROP COLUMN IF EXISTS release_year;
