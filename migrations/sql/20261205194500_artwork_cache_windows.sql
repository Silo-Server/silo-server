-- +goose Up
-- Displaced artwork and deleted collage rows wait 76 hours in the revision collector (the 72-hour URL
-- window plus the 4-hour default grace), so a link issued before the replacement stays valid until it
-- expires. The two functions below are the existing ones with only that interval changed.

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_displaced_artwork_revision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    old_row jsonb := to_jsonb(OLD);
    new_row jsonb;
    arg_index integer := 0;
    path_column text;
    image_type text;
    previous_path text;
    replacement_path text;
    cleanup_at timestamptz := NOW() + interval '76 hours';
BEGIN
    IF TG_OP = 'UPDATE' THEN
        new_row := to_jsonb(NEW);
    END IF;

    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        image_type := TG_ARGV[arg_index + 1];
        previous_path := old_row ->> path_column;
        replacement_path := CASE WHEN new_row IS NULL THEN NULL ELSE new_row ->> path_column END;

        IF COALESCE(BTRIM(previous_path), '') <> ''
           AND previous_path NOT LIKE '%://%'
           AND previous_path ~ '/original\.[^/]+$'
           AND (TG_OP = 'DELETE' OR previous_path IS DISTINCT FROM replacement_path) THEN
            INSERT INTO public.artwork_revision_gc_candidates (
                original_path, image_type, object_keys, not_before, next_attempt_at
            ) VALUES (previous_path, image_type, '{}', cleanup_at, cleanup_at)
            ON CONFLICT (original_path) DO UPDATE SET
                image_type = CASE
                    WHEN artwork_revision_gc_candidates.image_type = '' THEN EXCLUDED.image_type
                    ELSE artwork_revision_gc_candidates.image_type
                END,
                not_before = EXCLUDED.not_before,
                next_attempt_at = EXCLUDED.next_attempt_at,
                attempt_count = 0,
                locked_at = NULL,
                locked_by = '',
                last_error = '',
                updated_at = NOW();
        END IF;

        arg_index := arg_index + 2;
    END LOOP;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_collection_poster_objects(p_path text)
RETURNS void
LANGUAGE sql
AS $$
    INSERT INTO public.artwork_revision_gc_candidates (
        original_path, image_type, object_keys, not_before, next_attempt_at
    )
    SELECT p_path,
           'poster',
           ARRAY[
               p_path,
               regexp_replace(p_path, '/original(\.[^/]+)$', '/w500\1'),
               regexp_replace(p_path, '/original(\.[^/]+)$', '/w300\1')
           ],
           NOW() + interval '76 hours',
           NOW() + interval '76 hours'
    WHERE p_path NOT LIKE '%://%'
      AND p_path ~ '/original\.[^/]+$'
    ON CONFLICT (original_path) DO UPDATE SET
        object_keys = EXCLUDED.object_keys,
        not_before = EXCLUDED.not_before,
        next_attempt_at = EXCLUDED.next_attempt_at,
        attempt_count = 0,
        locked_at = NULL,
        locked_by = '',
        last_error = '',
        deleted_at = NULL,
        updated_at = NOW();
$$;
-- +goose StatementEnd

-- Queue a collection image the row no longer names, only when it lies directly
-- in that row's own image directory: <prefix>/<id>/<image type>/. A path the
-- row borrowed (another collection's image, an avatar, catalog art) is never
-- queued, which keeps the ownership check the handler cleanup made.
-- TG_ARGV[0] is the prefix; then pairs of (column, image type).
-- +goose StatementBegin
CREATE FUNCTION public.queue_displaced_collection_image()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    old_row jsonb := to_jsonb(OLD);
    new_row jsonb := to_jsonb(NEW);
    image_prefix text := TG_ARGV[0];
    arg_index integer := 1;
    path_column text;
    image_type text;
    owned_dir text;
    previous_path text;
    cleanup_at timestamptz := NOW() + interval '76 hours';
BEGIN
    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        image_type := TG_ARGV[arg_index + 1];
        previous_path := old_row ->> path_column;
        owned_dir := image_prefix || '/' || (old_row ->> 'id') || '/' || image_type || '/';

        IF previous_path IS DISTINCT FROM new_row ->> path_column
           AND left(previous_path, length(owned_dir)) = owned_dir
           AND strpos(substr(previous_path, length(owned_dir) + 1), '/') = 0
           AND previous_path ~ '/original\.[^/]+$' THEN
            INSERT INTO public.artwork_revision_gc_candidates (
                original_path, image_type, object_keys, not_before, next_attempt_at
            ) VALUES (previous_path, image_type, '{}', cleanup_at, cleanup_at)
            ON CONFLICT (original_path) DO UPDATE SET
                image_type = CASE
                    WHEN artwork_revision_gc_candidates.image_type = '' THEN EXCLUDED.image_type
                    ELSE artwork_revision_gc_candidates.image_type
                END,
                not_before = EXCLUDED.not_before,
                next_attempt_at = EXCLUDED.next_attempt_at,
                attempt_count = 0,
                locked_at = NULL,
                locked_by = '',
                last_error = '',
                updated_at = NOW();
        END IF;

        arg_index := arg_index + 2;
    END LOOP;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER library_collections_artwork_revision_gc_update
AFTER UPDATE OF poster_url, backdrop_url ON public.library_collections
FOR EACH ROW
WHEN (OLD.poster_url IS DISTINCT FROM NEW.poster_url
   OR OLD.backdrop_url IS DISTINCT FROM NEW.backdrop_url)
EXECUTE FUNCTION public.queue_displaced_collection_image(
    'collection-images', 'poster_url', 'poster', 'backdrop_url', 'backdrop'
);

CREATE TRIGGER user_personal_collections_artwork_revision_gc_update
AFTER UPDATE OF poster_url ON public.user_personal_collections
FOR EACH ROW
WHEN (OLD.poster_url IS DISTINCT FROM NEW.poster_url)
EXECUTE FUNCTION public.queue_displaced_collection_image(
    'user-collection-images', 'poster_url', 'poster'
);


-- +goose Down
DROP TRIGGER IF EXISTS user_personal_collections_artwork_revision_gc_update ON public.user_personal_collections;
DROP TRIGGER IF EXISTS library_collections_artwork_revision_gc_update ON public.library_collections;
DROP FUNCTION IF EXISTS public.queue_displaced_collection_image();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_displaced_artwork_revision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    old_row jsonb := to_jsonb(OLD);
    new_row jsonb;
    arg_index integer := 0;
    path_column text;
    image_type text;
    previous_path text;
    replacement_path text;
    cleanup_at timestamptz := NOW() + interval '24 hours';
BEGIN
    IF TG_OP = 'UPDATE' THEN
        new_row := to_jsonb(NEW);
    END IF;

    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        image_type := TG_ARGV[arg_index + 1];
        previous_path := old_row ->> path_column;
        replacement_path := CASE WHEN new_row IS NULL THEN NULL ELSE new_row ->> path_column END;

        IF COALESCE(BTRIM(previous_path), '') <> ''
           AND previous_path NOT LIKE '%://%'
           AND previous_path ~ '/original\.[^/]+$'
           AND (TG_OP = 'DELETE' OR previous_path IS DISTINCT FROM replacement_path) THEN
            INSERT INTO public.artwork_revision_gc_candidates (
                original_path, image_type, object_keys, not_before, next_attempt_at
            ) VALUES (previous_path, image_type, '{}', cleanup_at, cleanup_at)
            ON CONFLICT (original_path) DO UPDATE SET
                image_type = CASE
                    WHEN artwork_revision_gc_candidates.image_type = '' THEN EXCLUDED.image_type
                    ELSE artwork_revision_gc_candidates.image_type
                END,
                not_before = EXCLUDED.not_before,
                next_attempt_at = EXCLUDED.next_attempt_at,
                attempt_count = 0,
                locked_at = NULL,
                locked_by = '',
                last_error = '',
                updated_at = NOW();
        END IF;

        arg_index := arg_index + 2;
    END LOOP;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.queue_collection_poster_objects(p_path text)
RETURNS void
LANGUAGE sql
AS $$
    INSERT INTO public.artwork_revision_gc_candidates (
        original_path, image_type, object_keys, not_before, next_attempt_at
    )
    SELECT p_path,
           'poster',
           ARRAY[
               p_path,
               regexp_replace(p_path, '/original(\.[^/]+)$', '/w500\1'),
               regexp_replace(p_path, '/original(\.[^/]+)$', '/w300\1')
           ],
           NOW() + interval '24 hours',
           NOW() + interval '24 hours'
    WHERE p_path NOT LIKE '%://%'
      AND p_path ~ '/original\.[^/]+$'
    ON CONFLICT (original_path) DO UPDATE SET
        object_keys = EXCLUDED.object_keys,
        not_before = EXCLUDED.not_before,
        next_attempt_at = EXCLUDED.next_attempt_at,
        attempt_count = 0,
        locked_at = NULL,
        locked_by = '',
        last_error = '',
        deleted_at = NULL,
        updated_at = NOW();
$$;
-- +goose StatementEnd
