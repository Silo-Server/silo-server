-- +goose NO TRANSACTION
-- A scan recognizes a moved book file by its size and modification time, so it
-- looks cataloged files up by size. No other index leads with the size.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_book_size;
CREATE INDEX CONCURRENTLY idx_media_files_book_size ON public.media_files (file_size)
    WHERE base_type IN ('audiobook', 'ebook');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_book_size;
