-- +goose Up
-- The live TV images (channel logos, program images) a deployment whose
-- artwork is in object storage keeps in its assets store, as posters are
-- (internal/livetv/channellogo, Shared). A row is one image: digest stands
-- for the address it was fetched from, keyed by the server's secret, and is
-- never the address; original_key is the image's original in the store
-- named by store (the store's identity), its variants beside it. named_at
-- is when a list read or warming last found a channel or program naming
-- it: one nothing has named for a week is let go. An empty original_key is
-- an image the artwork reconcile found missing from the store: not stored,
-- and fetched again. Derived data: rebuilt by fetching again, and left out
-- of backups.
CREATE TABLE public.tv_image_objects (
    kind text NOT NULL,
    digest text NOT NULL,
    store text NOT NULL,
    original_key text NOT NULL,
    fetched_at timestamptz NOT NULL,
    named_at timestamptz NOT NULL,
    PRIMARY KEY (kind, digest),
    CONSTRAINT tv_image_objects_kind_check CHECK (kind IN ('channel-logo', 'program-image')),
    CONSTRAINT tv_image_objects_digest_check CHECK (digest ~ '^[0-9a-f]{32}$'),
    CONSTRAINT tv_image_objects_key_check CHECK (
        original_key = '' OR original_key ~ ('^tv-images/(logos|programs)/' || digest || '/[0-9a-f]{8}/'))
);

-- Forgetting reads each condition through its own index; the artwork
-- revision collector and reconcile look rows up by key.
CREATE INDEX tv_image_objects_named_idx ON public.tv_image_objects (kind, named_at);
CREATE INDEX tv_image_objects_store_idx ON public.tv_image_objects (kind, store);
CREATE INDEX tv_image_objects_key_idx ON public.tv_image_objects (original_key) WHERE original_key <> '';

-- A failure to fetch an image, held by every server of the deployment: the
-- image of digest gave none for source_id as it was (stamp), and is not
-- tried again before retry_at. A source refreshed or edited has a new stamp,
-- whose failures are its own.
CREATE TABLE public.tv_image_failures (
    kind text NOT NULL,
    digest text NOT NULL,
    source_id text NOT NULL,
    stamp text NOT NULL,
    failures integer NOT NULL,
    retry_at timestamptz NOT NULL,
    PRIMARY KEY (kind, digest, source_id, stamp),
    CONSTRAINT tv_image_failures_kind_check CHECK (kind IN ('channel-logo', 'program-image')),
    CONSTRAINT tv_image_failures_digest_check CHECK (digest ~ '^[0-9a-f]{32}$'),
    CONSTRAINT tv_image_failures_failures_check CHECK (failures > 0)
);

CREATE INDEX tv_image_failures_retry_idx ON public.tv_image_failures (kind, retry_at);

-- An image's objects are queued for deletion under its content's prefix,
-- tv-images/<logos|programs>/<digest>/<content>/.
ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$'
    OR prefix ~ '^tv-images/(logos|programs)/[0-9a-f]{32}/[0-9a-f]{8}/$');

-- An image let go, or stored again with another content, leaves its old
-- objects unnamed: they are queued two days out, past the day and a half a
-- URL handed out for them can last. A prefix already queued keeps the later
-- of the two times, as every writer of the queue does.
-- +goose StatementBegin
CREATE FUNCTION public.queue_displaced_tv_images()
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

CREATE TRIGGER tv_image_objects_queue_blob_gc
    AFTER UPDATE OF original_key, store OR DELETE ON public.tv_image_objects
    FOR EACH ROW
    EXECUTE FUNCTION public.queue_displaced_tv_images();

-- +goose Down
DROP TRIGGER IF EXISTS tv_image_objects_queue_blob_gc ON public.tv_image_objects;
DROP FUNCTION IF EXISTS public.queue_displaced_tv_images();
DELETE FROM public.blob_gc_queue WHERE prefix LIKE 'tv-images/%';
ALTER TABLE public.blob_gc_queue DROP CONSTRAINT blob_gc_queue_prefix_check;
ALTER TABLE public.blob_gc_queue ADD CONSTRAINT blob_gc_queue_prefix_check CHECK (
    prefix ~ '^chapter-images/[1-9][0-9]*/$'
    OR prefix ~ '^chapter-images/[1-9][0-9]*/((0|[1-9][0-9]*)(-[a-f0-9]{64})?|marker-[a-f0-9]{64}-[a-f0-9]{64})/w[1-9][0-9]*\.webp$'
    OR prefix ~ '^trickplay/[1-9][0-9]*/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/$'
    OR prefix ~ '^subtitles/embedded/[1-9][0-9]*/(0|[1-9][0-9]*)-[a-f0-9]{64}\.(mks|mp4)$');
DROP TABLE IF EXISTS public.tv_image_failures;
DROP TABLE IF EXISTS public.tv_image_objects;
