-- Artwork revisions stored the list of their objects twice, in object_keys and
-- published_keys. Servers now leave object_keys empty when published_keys holds
-- the list, and the artwork collector clears it on older rows. This function,
-- which looks for an image size in object_keys, has to read both.

-- +goose Up
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.reopen_image_ladder_backfill()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    new_row jsonb := to_jsonb(NEW);
    old_row jsonb;
    fence_version integer := TG_ARGV[0]::integer;
    arg_index integer := 1;
    path_column text;
    manifest_image_type text;
    rung_pattern text;
    cached_path text;
    previous_path text;
    state_version integer;
    changed_cached_path boolean := false;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        old_row := to_jsonb(OLD);
    END IF;

    -- Arguments after the version are (path column, image type, rung pattern)
    -- triplets. Find an affected local cached-path publication before taking
    -- the shared singleton lock. The lock is still taken even when the state is
    -- below the fenced version: that closes the ordering with a concurrent final
    -- confirmation.
    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        cached_path := new_row ->> path_column;
        previous_path := CASE WHEN old_row IS NULL THEN NULL ELSE old_row ->> path_column END;
        IF COALESCE(BTRIM(cached_path), '') <> ''
           AND cached_path NOT LIKE '%://%'
           AND (TG_OP = 'INSERT' OR cached_path IS DISTINCT FROM previous_path) THEN
            changed_cached_path := true;
            EXIT;
        END IF;
        arg_index := arg_index + 3;
    END LOOP;

    IF NOT changed_cached_path THEN
        RETURN NEW;
    END IF;

    SELECT backfilled_version
    INTO state_version
    FROM public.image_ladder_backfill_state
    WHERE id = 1
    FOR UPDATE;

    IF state_version < fence_version THEN
        RETURN NEW;
    END IF;

    arg_index := 1;
    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        manifest_image_type := TG_ARGV[arg_index + 1];
        rung_pattern := TG_ARGV[arg_index + 2];
        cached_path := new_row ->> path_column;
        previous_path := CASE WHEN old_row IS NULL THEN NULL ELSE old_row ->> path_column END;

        IF COALESCE(BTRIM(cached_path), '') <> ''
           AND cached_path NOT LIKE '%://%'
           AND (TG_OP = 'INSERT' OR cached_path IS DISTINCT FROM previous_path)
           AND NOT EXISTS (
               SELECT 1
               FROM public.artwork_revision_gc_candidates manifest
               WHERE manifest.original_path = cached_path
                 AND manifest.image_type = manifest_image_type
                 AND EXISTS (
                     SELECT 1
                     FROM unnest(manifest.object_keys || manifest.published_keys) object_key
                     WHERE object_key LIKE rung_pattern
                 )
           ) THEN
            UPDATE public.image_ladder_backfill_state
            SET backfilled_version = LEAST(backfilled_version, fence_version - 1),
                last_attempt_at = NULL,
                updated_at = NOW()
            WHERE id = 1;
            RETURN NEW;
        END IF;

        arg_index := arg_index + 3;
    END LOOP;

    RETURN NEW;
END;
$function$;
-- +goose StatementEnd

-- +goose Down
-- Builds from before read object_keys alone.
UPDATE public.artwork_revision_gc_candidates
SET object_keys = published_keys
WHERE cardinality(object_keys) = 0 AND cardinality(published_keys) > 0;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.reopen_image_ladder_backfill()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    new_row jsonb := to_jsonb(NEW);
    old_row jsonb;
    fence_version integer := TG_ARGV[0]::integer;
    arg_index integer := 1;
    path_column text;
    manifest_image_type text;
    rung_pattern text;
    cached_path text;
    previous_path text;
    state_version integer;
    changed_cached_path boolean := false;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        old_row := to_jsonb(OLD);
    END IF;

    -- Arguments after the version are (path column, image type, rung pattern)
    -- triplets. Find an affected local cached-path publication before taking
    -- the shared singleton lock. The lock is still taken even when the state is
    -- below the fenced version: that closes the ordering with a concurrent final
    -- confirmation.
    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        cached_path := new_row ->> path_column;
        previous_path := CASE WHEN old_row IS NULL THEN NULL ELSE old_row ->> path_column END;
        IF COALESCE(BTRIM(cached_path), '') <> ''
           AND cached_path NOT LIKE '%://%'
           AND (TG_OP = 'INSERT' OR cached_path IS DISTINCT FROM previous_path) THEN
            changed_cached_path := true;
            EXIT;
        END IF;
        arg_index := arg_index + 3;
    END LOOP;

    IF NOT changed_cached_path THEN
        RETURN NEW;
    END IF;

    SELECT backfilled_version
    INTO state_version
    FROM public.image_ladder_backfill_state
    WHERE id = 1
    FOR UPDATE;

    IF state_version < fence_version THEN
        RETURN NEW;
    END IF;

    arg_index := 1;
    WHILE arg_index < TG_NARGS LOOP
        path_column := TG_ARGV[arg_index];
        manifest_image_type := TG_ARGV[arg_index + 1];
        rung_pattern := TG_ARGV[arg_index + 2];
        cached_path := new_row ->> path_column;
        previous_path := CASE WHEN old_row IS NULL THEN NULL ELSE old_row ->> path_column END;

        IF COALESCE(BTRIM(cached_path), '') <> ''
           AND cached_path NOT LIKE '%://%'
           AND (TG_OP = 'INSERT' OR cached_path IS DISTINCT FROM previous_path)
           AND NOT EXISTS (
               SELECT 1
               FROM public.artwork_revision_gc_candidates manifest
               WHERE manifest.original_path = cached_path
                 AND manifest.image_type = manifest_image_type
                 AND EXISTS (
                     SELECT 1
                     FROM unnest(manifest.object_keys) object_key
                     WHERE object_key LIKE rung_pattern
                 )
           ) THEN
            UPDATE public.image_ladder_backfill_state
            SET backfilled_version = LEAST(backfilled_version, fence_version - 1),
                last_attempt_at = NULL,
                updated_at = NOW()
            WHERE id = 1;
            RETURN NEW;
        END IF;

        arg_index := arg_index + 3;
    END LOOP;

    RETURN NEW;
END;
$function$;
-- +goose StatementEnd
