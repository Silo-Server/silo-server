-- +goose Up
-- bytes is the size of an image's object, for the storage limit of program
-- images in the assets store and the space shown to an administrator: 0 for an
-- image stored before, until its next weekly check.
ALTER TABLE public.tv_image_objects ADD COLUMN bytes bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0);

-- Program images are kept on the server unless an administrator chooses the
-- bucket. A server that keeps them in its bucket already goes on doing so.
INSERT INTO public.server_settings (key, value)
VALUES ('tv.program_image_storage', 'bucket')
ON CONFLICT (key) DO NOTHING;
DELETE FROM public.server_settings
WHERE key = 'tv.program_image_storage'
  AND NOT EXISTS (SELECT 1 FROM public.tv_image_objects WHERE kind = 'program-image' AND original_key <> '');

-- +goose Down
DELETE FROM public.server_settings WHERE key IN ('tv.program_image_storage', 'tv.program_image_dir', 'tv.program_image_saving',
    'tv.program_image_max_bytes', 'tv.program_images_cleared_at');
ALTER TABLE public.tv_image_objects DROP COLUMN bytes;
