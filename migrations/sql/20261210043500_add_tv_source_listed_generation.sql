-- +goose Up
-- Follow-ups to a source's removal of channels it stops listing (contract
-- amendment 26).
--
-- listed_generation is the config generation of the source's last applied
-- refresh: the address its present channels were read under. Each channel's
-- address (tv_channel_locators) says the same, but a backup carries no
-- addresses and the source's row does, so after a restore the shrink gate
-- still tells a list read under another address (the address changed since,
-- on the live server or after the restore) from the same list cut short.
-- NULL: not known, and a channel with no address stored is judged by its
-- key. Filled here from the addresses stored now.
--
-- interrupted_refreshes counts the source's refreshes that failed or were
-- held since its removal clock last moved; a refresh that moves it sets 0.
-- A source whose refreshes keep being interrupted removes nothing, and the
-- source page says so.
ALTER TABLE public.tv_sources
    ADD COLUMN listed_generation bigint,
    ADD COLUMN interrupted_refreshes integer NOT NULL DEFAULT 0,
    ADD CONSTRAINT tv_sources_interrupted_refreshes_check CHECK (interrupted_refreshes >= 0);

UPDATE public.tv_sources s SET listed_generation = l.generation
FROM (
    SELECT c.source_id, max(l.config_generation) AS generation
    FROM public.tv_channel_locators l
    JOIN public.tv_channels c ON c.id = l.channel_id
    WHERE c.present
    GROUP BY c.source_id
) l
WHERE l.source_id = s.id;

-- +goose Down
ALTER TABLE public.tv_sources
    DROP CONSTRAINT tv_sources_interrupted_refreshes_check,
    DROP COLUMN interrupted_refreshes,
    DROP COLUMN listed_generation;
