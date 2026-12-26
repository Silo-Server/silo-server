-- +goose Up
-- Whether a stored logo's plate (tone) was judged: a logo a build before
-- plates stored has tone '' and was never judged, unlike one judged to have
-- none. The server judges those from the stored object in the background
-- (channellogo, judgePlates), once each; every row it records from now on
-- is judged as it is rendered.
ALTER TABLE public.tv_image_objects ADD COLUMN tone_judged boolean NOT NULL DEFAULT false;

CREATE INDEX tv_image_objects_unjudged_idx ON public.tv_image_objects (kind, store)
    WHERE NOT tone_judged AND original_key <> '';

-- +goose Down
DROP INDEX IF EXISTS public.tv_image_objects_unjudged_idx;
ALTER TABLE public.tv_image_objects DROP COLUMN IF EXISTS tone_judged;
