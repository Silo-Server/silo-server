-- +goose Up
-- A program image is stored in the assets store once for its content, under
-- tv-images/programs/c<content>/, whatever addresses name it: several rows
-- can name one object, and a row's key no longer begins with its digest. The
-- object is queued for deletion by its exact key, so that deleting it lists
-- nothing; the collector keeps it while any row names it. Objects stored
-- before stay under their digest and are deleted by prefix, as channel logos
-- are.
ALTER TABLE public.tv_image_objects DROP CONSTRAINT tv_image_objects_key_check;
ALTER TABLE public.tv_image_objects ADD CONSTRAINT tv_image_objects_key_check CHECK (
    original_key = ''
    OR original_key ~ ('^tv-images/(logos|programs)/' || digest || '/[0-9a-f]{8}/')
    OR (kind = 'program-image' AND original_key ~ '^tv-images/programs/c[0-9a-f]{32}/still/original\.[0-9a-f]{64}\.webp$'));

ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$'
    OR prefix ~ '^tv-images/(logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/$'
    OR prefix ~ '^tv-channel-images/[1-9][0-9]*/$'
    OR prefix ~ '^tv-images/programs/c[0-9a-f]{32}/still/original\.[0-9a-f]{64}\.webp$');

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_displaced_tv_images()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    displaced text;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.original_key = OLD.original_key AND NEW.store = OLD.store THEN
        RETURN NULL;
    END IF;
    displaced := COALESCE(
        substring(OLD.original_key FROM '^(tv-images/(?:logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/)'),
        substring(OLD.original_key FROM '^(tv-images/programs/c[0-9a-f]{32}/still/original\.[0-9a-f]{64}\.webp)$'));
    IF displaced IS NOT NULL
        AND (TG_OP = 'DELETE' OR NOT starts_with(NEW.original_key, displaced) OR NEW.store <> OLD.store) THEN
        INSERT INTO public.blob_gc_queue (prefix, not_before)
        VALUES (displaced, now() + interval '48 hours')
        ON CONFLICT (prefix) DO UPDATE
        SET not_before = GREATEST(public.blob_gc_queue.not_before, EXCLUDED.not_before);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Only the shared objects' rows: a digest of the older form can begin with c.
DELETE FROM public.tv_image_objects WHERE original_key ~ '^tv-images/programs/c[0-9a-f]{32}/';
DELETE FROM public.blob_gc_queue WHERE prefix ~ '^tv-images/programs/c[0-9a-f]{32}/';
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_displaced_tv_images()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    displaced text;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.original_key = OLD.original_key AND NEW.store = OLD.store THEN
        RETURN NULL;
    END IF;
    displaced := substring(OLD.original_key FROM '^(tv-images/(?:logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/)');
    IF displaced IS NOT NULL
        AND (TG_OP = 'DELETE' OR NOT starts_with(NEW.original_key, displaced) OR NEW.store <> OLD.store) THEN
        INSERT INTO public.blob_gc_queue (prefix, not_before)
        VALUES (displaced, now() + interval '48 hours')
        ON CONFLICT (prefix) DO UPDATE
        SET not_before = GREATEST(public.blob_gc_queue.not_before, EXCLUDED.not_before);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$'
    OR prefix ~ '^tv-images/(logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/$'
    OR prefix ~ '^tv-channel-images/[1-9][0-9]*/$');
ALTER TABLE public.tv_image_objects DROP CONSTRAINT tv_image_objects_key_check;
ALTER TABLE public.tv_image_objects ADD CONSTRAINT tv_image_objects_key_check CHECK (
    original_key = '' OR original_key ~ ('^tv-images/(logos|programs)/' || digest || '/[0-9a-f]{8}/'));
