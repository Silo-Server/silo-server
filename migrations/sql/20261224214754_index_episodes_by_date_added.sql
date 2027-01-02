-- +goose NO TRANSACTION
-- Jellyfin apps list a library's newest episodes by the date each was added.
-- Without this index every page read and sorted every episode on the server.
-- content_id is the order's tie-break: a scan or an import can give thousands
-- of episodes one date, which an index on the date alone would leave to sort.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_created_at_content;
CREATE INDEX CONCURRENTLY idx_episodes_created_at_content
    ON public.episodes (created_at, content_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_created_at_content;
