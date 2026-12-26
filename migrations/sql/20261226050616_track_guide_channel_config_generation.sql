-- +goose Up
-- Channel lists commit before schedules. For existing lists retain the
-- previous permission check until the next channel list is committed.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN channels_config_generation bigint NOT NULL DEFAULT 0;
UPDATE public.tv_epg_sources SET channels_config_generation = published_generation;

-- +goose Down
ALTER TABLE public.tv_epg_sources DROP COLUMN channels_config_generation;
