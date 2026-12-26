-- +goose NO TRANSACTION

-- +goose Up
-- Files and episode memberships record the scan run that first saw them. The
-- server only copies that id between rows and never looks the run up, so it
-- does not need a foreign key. With one, deleting a run rewrote every row it
-- first saw: for a library's first scan that is the whole library, in one
-- transaction that recomputes each episode's catalog entry. Scans writing those
-- files waited for it, and a scan copying the id to a restored membership then
-- failed. Without the keys, Database Maintenance deletes old runs without
-- touching files, and the ids they leave behind name runs that are gone.
--
-- The indexes existed only for the foreign keys' ON DELETE SET NULL.
--
-- Dropping a constraint needs a brief ACCESS EXCLUSIVE lock. The wait is
-- bounded so a long reader cannot queue every later read behind it: the
-- migration then fails and the next start tries again. Every statement is safe
-- to run again.
SET lock_timeout = '1min';

ALTER TABLE public.media_files
    DROP CONSTRAINT IF EXISTS media_files_first_seen_scan_run_id_fkey,
    DROP CONSTRAINT IF EXISTS media_files_held_episode_first_seen_scan_run_id_fkey;

ALTER TABLE public.episode_libraries
    DROP CONSTRAINT IF EXISTS episode_libraries_first_seen_scan_run_id_fkey;

RESET lock_timeout;

DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_first_seen_scan_run_id;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_held_episode_first_seen_scan_run_id;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_libraries_first_seen_scan_run_id;

-- +goose Down
-- Nothing to restore: older servers work without the keys. Adding them back,
-- even NOT VALID, would fail any scan that copies the id of a deleted run.
