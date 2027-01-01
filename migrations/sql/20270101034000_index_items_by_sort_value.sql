-- +goose NO TRANSACTION
-- A list of movies or series sorted by runtime or release date read and sorted
-- every match for each page. With these indexes a page finds the next titles by
-- sort value, in either direction (internal/catalog/sort_window.go). They hold
-- no title or ID: few values exist, so they stay about a tenth of the size of
-- ones that do.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_type_runtime;
CREATE INDEX CONCURRENTLY idx_media_items_type_runtime
    ON public.media_items (type, runtime);
-- A title without a release date sorts by its first_air_date. The movies and
-- shows that have a release date are in idx_media_items_release_date.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_undated_first_air_date;
CREATE INDEX CONCURRENTLY idx_media_items_undated_first_air_date
    ON public.media_items ((NULLIF(BTRIM(first_air_date), '')))
    WHERE release_date IS NULL AND NULLIF(BTRIM(first_air_date), '') IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_undated_first_air_date;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_type_runtime;
