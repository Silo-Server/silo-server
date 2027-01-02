-- +goose NO TRANSACTION

-- +goose Up
-- These hold only files in overlapping libraries.
-- A canceled build can leave an invalid index with this name.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_shared_library_ids;
CREATE INDEX CONCURRENTLY idx_media_files_shared_library_ids
    ON public.media_files USING gin (shared_library_ids)
    WHERE shared_library_ids <> '{}';

-- Finds a title's shared files without reading all of its files.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_shared_content;
CREATE INDEX CONCURRENTLY idx_media_files_shared_content
    ON public.media_files (content_id)
    WHERE shared_library_ids <> '{}';

-- Until the table is analyzed, the planner takes many files for shared ones.
ANALYZE public.media_files;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_shared_content;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_shared_library_ids;
