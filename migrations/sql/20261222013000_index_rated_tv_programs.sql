-- +goose Up
-- The ratings of the programs ahead decide which live channels a profile with
-- a rating limit lists. Many guides rate nothing, and then the index is
-- empty and the answer costs no pass over the guide.
CREATE INDEX IF NOT EXISTS tv_epg_programs_rated_idx ON public.tv_epg_programs (end_at, channel_id, rating)
    WHERE origin = 'xmltv' AND rating <> '';

-- +goose Down
DROP INDEX IF EXISTS public.tv_epg_programs_rated_idx;
