-- +goose Up
-- A refresh that would shrink a source's lineup or a guide's document far
-- below what was there is held: nothing it read is applied, the source's
-- status says 'held', and these columns keep what it read until a later
-- refresh is back within bounds, the source's address changes, or an
-- administrator applies one. Nothing applies a held refresh on its own, and
-- an administrator's force belongs to the one refresh it was sent with, so
-- none of that is stored.
--
-- held_listed (a playlist or tuner source) is how many channels the held
-- lineup lists, held_absent how many present ones it would mark absent and
-- held_new how many it lists that are not present; held_channels and
-- held_programs (a guide source) what the held document holds. held_since is
-- when the source was first held, of the refreshes held since one was last
-- applied: it is shown, and dates the daily log line of a hold that lasts.
--
-- Both tables are small (a server has a few dozen sources at most), so the
-- checks are replaced in the migration's transaction.
ALTER TABLE public.tv_sources
    ADD COLUMN IF NOT EXISTS held_listed integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS held_absent integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS held_new integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS held_since timestamptz,
    DROP CONSTRAINT IF EXISTS tv_sources_status_check,
    ADD CONSTRAINT tv_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed', 'held'));

ALTER TABLE public.tv_epg_sources
    ADD COLUMN IF NOT EXISTS held_channels integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS held_programs integer NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS held_since timestamptz,
    DROP CONSTRAINT IF EXISTS tv_epg_sources_status_check,
    ADD CONSTRAINT tv_epg_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed', 'held'));

-- +goose Down
-- An older build knows no 'held': a held source shows what it last applied,
-- as 'ok'.
UPDATE public.tv_sources SET status = 'ok', status_code = '' WHERE status = 'held';
UPDATE public.tv_epg_sources SET status = 'ok', status_code = '' WHERE status = 'held';
ALTER TABLE public.tv_sources
    DROP CONSTRAINT IF EXISTS tv_sources_status_check,
    ADD CONSTRAINT tv_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed')),
    DROP COLUMN IF EXISTS held_since,
    DROP COLUMN IF EXISTS held_new,
    DROP COLUMN IF EXISTS held_absent,
    DROP COLUMN IF EXISTS held_listed;
ALTER TABLE public.tv_epg_sources
    DROP CONSTRAINT IF EXISTS tv_epg_sources_status_check,
    ADD CONSTRAINT tv_epg_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed')),
    DROP COLUMN IF EXISTS held_since,
    DROP COLUMN IF EXISTS held_programs,
    DROP COLUMN IF EXISTS held_channels;
