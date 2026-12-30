-- +goose Up
-- When a library's first full scan ended, per content kind. A title whose file
-- was there by then is back catalog, however late it matches. The scan stores
-- it before it counts as completed, so before the seed marks, which older
-- builds read as "everything here has been recorded". Libraries first scanned
-- by an older build have no row, and only the 14-day window (newReleaseWindow)
-- applies to them.
CREATE TABLE public.notification_first_scans (
    library_id integer NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    kind text NOT NULL,
    ended_at timestamptz NOT NULL,
    PRIMARY KEY (library_id, kind)
);

-- +goose Down
DROP TABLE IF EXISTS public.notification_first_scans;
