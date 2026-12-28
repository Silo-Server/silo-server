-- +goose Up
-- A stored logo's plate, judged by the server as it rendered the logo
-- (internal/livetv/channellogo, toneOfImage): light art goes on a dark
-- plate, dark art on a light one, and '' is a logo that brings its own
-- ground or is neither. List reads give it with the logo's URL, so a client
-- that cannot read the pixels of an image of another origin draws the logo
-- on the right plate all the same.
ALTER TABLE public.tv_image_objects
    ADD COLUMN tone text NOT NULL DEFAULT '',
    ADD CONSTRAINT tv_image_objects_tone_check CHECK (tone IN ('', 'light', 'dark'));

-- +goose Down
ALTER TABLE public.tv_image_objects DROP COLUMN IF EXISTS tone;
