-- +goose NO TRANSACTION
-- A viewer with a playback-quality ceiling is not offered a movie with no
-- present file within it, so each of their listings, counts and filter values
-- checks the movies' files (catalog.moviePlayableUnderCeilingSQL). This index
-- holds the present files that name no episode, with the two columns the check
-- reads, so the check skips episode files and rarely reads the table. Files of
-- books and extras name no episode either, so they are in it too.

-- +goose Up
-- Dropping first clears an invalid index left by an interrupted run.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_present_movie;
CREATE INDEX CONCURRENTLY idx_media_files_present_movie
    ON public.media_files (content_id) INCLUDE (resolution, media_folder_id)
    WHERE missing_since IS NULL AND episode_id IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_files_present_movie;
