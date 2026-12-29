-- +goose Up
-- What a guide channel's suggestions read beside its names, kept by every
-- refresh as matching read it: how many <channel> elements declared its id
-- and the first name of each (at most livetv.MaxDeclaredNames), so that a
-- suggestion holds a guide channel stamped onto unrelated channels apart, as
-- matching does. Rows a build before this stored have none (declarations 0),
-- read as declared once, until the next refresh.
ALTER TABLE public.tv_epg_source_channels
    ADD COLUMN IF NOT EXISTS declarations integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS declared text[] NOT NULL DEFAULT '{}';

-- A suggestion for a guide whose names do not fit in memory finds the guide
-- channel a channel's guide id names by its key, or the key but for case.
CREATE INDEX IF NOT EXISTS tv_epg_source_channels_folded_key_idx
    ON public.tv_epg_source_channels (epg_source_id, lower(channel_key));

-- channels_generation counts the channel lists a guide source's refreshes
-- stored: one more for each, in the transaction that stores it. What is
-- kept of a guide's channels in memory (livetv.GuideNamesCache) is kept for
-- one generation; 0 is a guide source that has stored none.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN IF NOT EXISTS channels_generation bigint NOT NULL DEFAULT 0;
UPDATE public.tv_epg_sources s SET channels_generation = 1
    WHERE EXISTS (SELECT 1 FROM public.tv_epg_source_channels c WHERE c.epg_source_id = s.id);

-- +goose Down
DROP INDEX IF EXISTS public.tv_epg_source_channels_folded_key_idx;
ALTER TABLE public.tv_epg_sources DROP COLUMN IF EXISTS channels_generation;
ALTER TABLE public.tv_epg_source_channels
    DROP COLUMN IF EXISTS declared,
    DROP COLUMN IF EXISTS declarations;
