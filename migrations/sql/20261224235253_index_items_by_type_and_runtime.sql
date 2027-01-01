-- +goose NO TRANSACTION
-- A list of movies or series sorted by runtime read and sorted every match for
-- each page. This index finds the next titles by runtime, in either direction
-- (internal/catalog/sort_window.go). It holds no title or ID: few runtimes
-- exist, so it stays about a tenth of the size of one that does.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_type_runtime;
CREATE INDEX CONCURRENTLY idx_media_items_type_runtime
    ON public.media_items (type, runtime);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_type_runtime;
