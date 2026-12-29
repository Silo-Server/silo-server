-- +goose Up
-- The live sources a TV guide source gives listings to: every one ('all'), or
-- those of tv_epg_source_scope alone ('sources'). Every guide source there is
-- stays 'all'. One limited to live sources that were all deleted has no rows
-- and matches nothing.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN scope text NOT NULL DEFAULT 'all',
    ADD CONSTRAINT tv_epg_sources_scope_check CHECK (scope IN ('all', 'sources'));

CREATE TABLE public.tv_epg_source_scope (
    epg_source_id text NOT NULL REFERENCES public.tv_epg_sources (id) ON DELETE CASCADE,
    source_id text NOT NULL REFERENCES public.tv_sources (id) ON DELETE CASCADE,
    PRIMARY KEY (epg_source_id, source_id)
);
CREATE INDEX tv_epg_source_scope_source_idx ON public.tv_epg_source_scope (source_id);

-- When the latest of the misses was: a limited guide source gives a channel up
-- by its own refreshes, not by time passing. NULL for misses that a server
-- from before this column counted.
ALTER TABLE public.tv_channel_guide_misses ADD COLUMN last_missed_at timestamp with time zone;

-- +goose Down
ALTER TABLE public.tv_channel_guide_misses DROP COLUMN last_missed_at;
-- A limited guide source gives listings to every live source again.
DROP TABLE public.tv_epg_source_scope;
ALTER TABLE public.tv_epg_sources DROP COLUMN scope;
