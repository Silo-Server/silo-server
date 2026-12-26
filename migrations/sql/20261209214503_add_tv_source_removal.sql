-- +goose Up
-- What a source does with a channel it stops listing (contract amendment 26):
-- the channel leaves every lineup at that refresh, as before, and is
-- deleted, with everything that hangs off it, once the source has counted
-- remove_unlisted_after_days since the first applied refresh that did not
-- list it (0: at that refresh).
--
-- The count is the source's removal clock: seconds it has been on and
-- refreshing successfully. Each successful refresh of a source that is on
-- adds the time since the one before, on the database's clock, at most the
-- lesser of two refresh intervals and a day (a day when it refreshes by
-- hand), by removal_clock_interval, the interval in force when that gap
-- began; removal_clock_at is when the count reached. A refresh that fails
-- or is held, turning the source off, changing its address, refresh
-- interval, window or changes_heavily, and a backup restore stop the clock
-- (removal_clock_at NULL); the next successful refresh starts it again
-- without counting the gap, and removes nothing.
--
-- absent_clock is the source's removal clock when the channel went absent,
-- NULL while it is listed. A channel absent before this migration has none
-- and counts as absent from clock 0: from the migration.
--
-- counted_refreshes counts the source's refreshes that moved the clock, and
-- absent_from_refresh is the first of them that did not list the channel
-- (NULL, from before the migration: the first after it). Past its window a
-- channel goes only once two of them have not listed it; at a window of 0,
-- at the first. No row is rewritten: adding a column without a default, or with a constant one,
-- leaves the rows as they are.
--
-- changes_heavily, when true, keeps the shrink gate from holding the
-- source's refreshes for marking most of its channels absent (status code
-- shrank). A rekeyed list is still held.
ALTER TABLE public.tv_sources
    ADD COLUMN remove_unlisted_after_days integer NOT NULL DEFAULT 7,
    ADD COLUMN changes_heavily boolean NOT NULL DEFAULT false,
    ADD COLUMN removal_clock bigint NOT NULL DEFAULT 0,
    ADD COLUMN removal_clock_at timestamptz,
    ADD COLUMN removal_clock_interval integer NOT NULL DEFAULT 0,
    ADD COLUMN counted_refreshes bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT tv_sources_remove_unlisted_after_days_check
        CHECK (remove_unlisted_after_days BETWEEN 0 AND 365),
    ADD CONSTRAINT tv_sources_removal_clock_check CHECK (removal_clock >= 0);

ALTER TABLE public.tv_channels
    ADD COLUMN absent_clock bigint,
    ADD COLUMN absent_from_refresh bigint;

-- A removed channel's uploaded logo directory is queued for the collector
-- (internal/blobgc) in the removal's own transaction.
ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$'
    OR prefix ~ '^tv-images/(logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/$'
    OR prefix ~ '^tv-channel-images/[1-9][0-9]*/$');

-- +goose Down
DELETE FROM public.blob_gc_queue WHERE prefix LIKE 'tv-channel-images/%';
ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$'
    OR prefix ~ '^tv-images/(logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/$');
ALTER TABLE public.tv_channels DROP COLUMN IF EXISTS absent_from_refresh, DROP COLUMN IF EXISTS absent_clock;
ALTER TABLE public.tv_sources
    DROP CONSTRAINT IF EXISTS tv_sources_removal_clock_check,
    DROP CONSTRAINT IF EXISTS tv_sources_remove_unlisted_after_days_check,
    DROP COLUMN IF EXISTS counted_refreshes,
    DROP COLUMN IF EXISTS removal_clock_interval,
    DROP COLUMN IF EXISTS removal_clock_at,
    DROP COLUMN IF EXISTS removal_clock,
    DROP COLUMN IF EXISTS changes_heavily,
    DROP COLUMN IF EXISTS remove_unlisted_after_days;
