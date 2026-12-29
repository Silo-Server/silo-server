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

-- +goose Down
-- A limited guide source gives listings to every live source again.
DROP TABLE public.tv_epg_source_scope;
ALTER TABLE public.tv_epg_sources DROP COLUMN scope;
