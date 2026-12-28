-- +goose NO TRANSACTION
-- The Recently Released row of a books library read and sorted every book in it.
-- This index is in the order of the row, undated books last, so the row stops at
-- its last card. It covers books only and costs other libraries nothing; movies have
-- idx_media_items_movie_release_date_desc_content.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_book_release_date;
CREATE INDEX CONCURRENTLY idx_media_items_book_release_date
    ON public.media_items (release_date DESC NULLS LAST, content_id)
    WHERE type IN ('book', 'audiobook', 'ebook');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_book_release_date;
