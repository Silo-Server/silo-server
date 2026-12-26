-- +goose NO TRANSACTION
-- +goose Up
-- Cleanup checks one title across every profile. The history and progress
-- indexes led by user and profile cannot seek directly to that title.
-- Discard incomplete concurrent builds before retrying a failed migration.
-- +goose StatementBegin
DO $$
DECLARE
    invalid_index regclass;
BEGIN
    FOR invalid_index IN
        SELECT indexrelid FROM pg_index
        WHERE indexrelid IN (to_regclass('public.idx_user_watch_history_item'),
                             to_regclass('public.idx_user_watch_progress_item'))
          AND NOT indisvalid
    LOOP
        EXECUTE format('DROP INDEX %s', invalid_index);
    END LOOP;
END;
$$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_user_watch_history_item
    ON public.user_watch_history (media_item_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_user_watch_progress_item
    ON public.user_watch_progress (media_item_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_watch_progress_item;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_watch_history_item;
