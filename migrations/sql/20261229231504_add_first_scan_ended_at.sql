-- +goose Up
-- When the library's first full scan ended. A title whose file was there by
-- then is back catalog, however late it matches. NULL for libraries marked by
-- an older build or by the startup task: nothing recorded when their first
-- scan ended, so only the 14-day window (newReleaseWindow) judges them.
ALTER TABLE public.notification_library_seed_state
    ADD COLUMN IF NOT EXISTS first_scan_ended_at timestamptz;
ALTER TABLE public.notification_content_seed_state
    ADD COLUMN IF NOT EXISTS first_scan_ended_at timestamptz;

-- +goose Down
ALTER TABLE public.notification_content_seed_state DROP COLUMN IF EXISTS first_scan_ended_at;
ALTER TABLE public.notification_library_seed_state DROP COLUMN IF EXISTS first_scan_ended_at;
