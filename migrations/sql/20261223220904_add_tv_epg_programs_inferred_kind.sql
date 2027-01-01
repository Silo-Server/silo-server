-- +goose Up
-- What a guide refresh infers a live channel's program is ("movie",
-- "series"; internal/tv/programkind), kept apart from what the guide itself
-- states. A column with a default, which PostgreSQL adds without rewriting
-- the table; the next refresh fills it.
ALTER TABLE public.tv_epg_programs
    ADD COLUMN IF NOT EXISTS inferred_kind text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE public.tv_epg_programs
    DROP COLUMN IF EXISTS inferred_kind;
