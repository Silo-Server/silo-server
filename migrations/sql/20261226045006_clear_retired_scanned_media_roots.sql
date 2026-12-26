-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
BEGIN
    -- Wait briefly for VACUUM or ANALYZE. This lock lets old scanners read
    -- and write. Never queue the exclusive lock behind a running scan.
    SET LOCAL lock_timeout = '1500ms';
    LOCK TABLE ONLY public.scanned_media_roots IN SHARE UPDATE EXCLUSIVE MODE;
    LOCK TABLE ONLY public.scanned_media_roots IN ACCESS EXCLUSIVE MODE NOWAIT;
    TRUNCATE TABLE ONLY public.scanned_media_roots RESTRICT;
    PERFORM set_config('lock_timeout', previous_timeout, true);
EXCEPTION WHEN lock_not_available THEN
    -- Goose records this one-time cleanup as complete even if the cache stays.
    NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- The schema is unchanged. Keep any summaries an older scanner has rebuilt.
SELECT 1;
