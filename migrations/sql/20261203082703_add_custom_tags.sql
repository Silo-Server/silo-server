-- +goose NO TRANSACTION

-- +goose Up
-- Custom tags are free-text labels a metadata curator puts on a movie or
-- series. No metadata provider writes them, so a refresh never changes them.
-- A profile's excluded_tags hide every title carrying one of those tags (and
-- every season and episode of such a series). Both columns hold tags as the
-- server normalizes them (trimmed, inner whitespace collapsed, case-folded), so
-- they match exactly and the database's locale never folds case.
--
-- Constant defaults are catalog-only changes and rewrite no row, so existing
-- titles carry no tags and existing profiles exclude none.
--
-- The file runs without a wrapping transaction so the index builds
-- concurrently while the catalog keeps serving reads. Every statement is safe
-- to re-run after a partial failure.
--
-- Each ALTER needs a brief ACCESS EXCLUSIVE lock. Waiting for it behind a long
-- reader, such as a backup, would queue every later read of the table behind
-- the ALTER, so the wait is bounded: when the lock is not free within a
-- minute, the migration fails, startup fails with a lock timeout, and the next
-- start tries again. Goose runs this file on one session, so the setting is
-- reset before the concurrent index build, which waits for older transactions
-- without blocking anyone.
SET lock_timeout = '1min';

ALTER TABLE public.media_items
    ADD COLUMN IF NOT EXISTS custom_tags text[] NOT NULL DEFAULT '{}';

ALTER TABLE public.user_profiles
    ADD COLUMN IF NOT EXISTS excluded_tags text[] NOT NULL DEFAULT '{}';

RESET lock_timeout;

-- The tag list reads only tagged titles, which are few next to the catalog,
-- so a partial index keeps it from scanning every item.
-- A failed concurrent build leaves an invalid index, so drop before building.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_custom_tags;
CREATE INDEX CONCURRENTLY idx_media_items_custom_tags
ON public.media_items USING btree (content_id)
WHERE custom_tags <> '{}';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_custom_tags;

SET lock_timeout = '1min';

ALTER TABLE public.user_profiles
    DROP COLUMN IF EXISTS excluded_tags;

ALTER TABLE public.media_items
    DROP COLUMN IF EXISTS custom_tags;

RESET lock_timeout;
