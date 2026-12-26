-- +goose Up
-- How a source's refreshes go: when one was last applied, since when they
-- fail in a row and how many have. last_refresh_at stays the last attempt,
-- whatever came of it. Both tables are small (a server has a few dozen
-- sources at most).
ALTER TABLE public.tv_sources
    ADD COLUMN IF NOT EXISTS last_success_at timestamptz,
    ADD COLUMN IF NOT EXISTS failing_since timestamptz,
    ADD COLUMN IF NOT EXISTS consecutive_failures integer NOT NULL DEFAULT 0;

-- channels_lost and channels_gained are the last applied refresh's: the
-- channels turned on that had listings from the guide before it and get none
-- from what it read, and the reverse. NULL until a refresh counts them.
-- early_refresh_at is when to read the guide again before its interval is
-- up, because many channels' listings run out by then.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN IF NOT EXISTS last_success_at timestamptz,
    ADD COLUMN IF NOT EXISTS failing_since timestamptz,
    ADD COLUMN IF NOT EXISTS consecutive_failures integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS channels_lost integer,
    ADD COLUMN IF NOT EXISTS channels_gained integer,
    ADD COLUMN IF NOT EXISTS early_refresh_at timestamptz;

-- What the rows already say. A source that is ok was refreshed when it was
-- last refreshed; a live source that is not was last applied when its
-- channels were last seen, and has failed since the refresh after that.
UPDATE public.tv_epg_sources SET last_success_at = last_refresh_at WHERE status = 'ok';
UPDATE public.tv_epg_sources SET failing_since = last_refresh_at, consecutive_failures = 1 WHERE status = 'failed';
UPDATE public.tv_sources s SET last_success_at = CASE WHEN s.status = 'ok' THEN s.last_refresh_at ELSE seen.at END
FROM (SELECT source_id, max(last_seen_at) AS at FROM public.tv_channels WHERE source_id <> 'scheduled' GROUP BY source_id) seen
WHERE seen.source_id = s.id AND s.kind <> 'scheduled';
UPDATE public.tv_sources SET consecutive_failures = 1,
    failing_since = LEAST(last_refresh_at, last_success_at + make_interval(secs => refresh_interval_seconds))
WHERE kind <> 'scheduled' AND status = 'failed';

-- Live channels whose guide channel the last applied refreshes of their
-- guide did not have: how many in a row, and since when. Such a channel
-- keeps the listings it has for a while. A table of its own: a write to
-- tv_channels moves every viewer's lineup, and this changes nothing in one.
CREATE TABLE IF NOT EXISTS public.tv_channel_guide_misses (
    channel_id text PRIMARY KEY REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    epg_source_id text NOT NULL REFERENCES public.tv_epg_sources (id) ON DELETE CASCADE,
    misses integer NOT NULL,
    since timestamptz NOT NULL,
    CONSTRAINT tv_channel_guide_misses_check CHECK (misses > 0)
);
CREATE INDEX IF NOT EXISTS tv_channel_guide_misses_source_idx ON public.tv_channel_guide_misses (epg_source_id);

-- +goose Down
DROP TABLE IF EXISTS public.tv_channel_guide_misses;
ALTER TABLE public.tv_epg_sources
    DROP COLUMN IF EXISTS early_refresh_at,
    DROP COLUMN IF EXISTS channels_gained,
    DROP COLUMN IF EXISTS channels_lost,
    DROP COLUMN IF EXISTS consecutive_failures,
    DROP COLUMN IF EXISTS failing_since,
    DROP COLUMN IF EXISTS last_success_at;
ALTER TABLE public.tv_sources
    DROP COLUMN IF EXISTS consecutive_failures,
    DROP COLUMN IF EXISTS failing_since,
    DROP COLUMN IF EXISTS last_success_at;
