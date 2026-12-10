-- +goose Up
-- Seek previews can come from a sidecar another tool wrote beside the video
-- (a Jellyfin .trickplay folder or an Emby/Roku .bif file) instead of FFmpeg.
-- trickplay_generate keeps FFmpeg as the fallback when no usable sidecar is
-- there; false imports sidecars only.
ALTER TABLE public.media_folders
    ADD COLUMN trickplay_generate boolean NOT NULL DEFAULT true;

-- observed_sidecar_fp is the sidecar fingerprint the last scan saw beside the
-- file (NULL until a scan has looked, '' when it saw none), and
-- evaluated_sidecar_fp the one the last worker attempt acted on. A difference
-- requeues the row. sidecar_status says why a row has no sidecar previews,
-- and sidecar_recipe the preview settings the attempt read the sidecar under:
-- a sidecar refused under other settings is read again.
ALTER TABLE public.media_file_trickplay
    ADD COLUMN observed_sidecar_fp text,
    ADD COLUMN evaluated_sidecar_fp text NOT NULL DEFAULT '',
    ADD COLUMN sidecar_status text,
    ADD COLUMN sidecar_recipe text,
    ADD CONSTRAINT media_file_trickplay_sidecar_status_check
        CHECK (sidecar_status IS NULL OR sidecar_status IN ('awaiting_sidecar', 'sidecar_stale', 'sidecar_invalid'));

-- +goose Down
-- Hand the rows a sidecar-aware server took (recipe_version 2) back to older
-- servers, and wake the ones it parked. An older server's reconcile then
-- regenerates sidecar previews, whose recipe it does not know, with FFmpeg.
UPDATE public.media_file_trickplay
SET recipe_version = 1, updated_at = now(),
    available_at = CASE WHEN available_at = 'infinity'::timestamptz THEN now() ELSE available_at END
WHERE recipe_version > 1;

ALTER TABLE public.media_file_trickplay
    DROP CONSTRAINT IF EXISTS media_file_trickplay_sidecar_status_check,
    DROP COLUMN IF EXISTS sidecar_recipe,
    DROP COLUMN IF EXISTS sidecar_status,
    DROP COLUMN IF EXISTS evaluated_sidecar_fp,
    DROP COLUMN IF EXISTS observed_sidecar_fp;

ALTER TABLE public.media_folders DROP COLUMN IF EXISTS trickplay_generate;
