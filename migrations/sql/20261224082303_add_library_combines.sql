-- +goose Up
-- Combining two books libraries runs in batches, so for a while the books of the
-- source are in both. A row without finished_at stands for such a pair. As long
-- as there is one, the triggers below keep the two libraries as the
-- administrator saw them, and keep everyone seeing both of them or neither.
--
-- plan is what the administrator agreed to. The run reads from it what the
-- libraries were like before. The source is gone at the end and the row stays,
-- for a job that is run again after that.
CREATE TABLE public.library_combines (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source_library_id integer NOT NULL,
    target_library_id integer NOT NULL REFERENCES public.media_folders(id) ON DELETE CASCADE,
    revision text NOT NULL,
    plan jsonb NOT NULL,
    created_by integer REFERENCES public.users(id) ON DELETE SET NULL,
    created_at timestamp with time zone NOT NULL DEFAULT now(),
    -- Set once books may move: the job waits first (librarycombine.staleAccess).
    moving_since timestamp with time zone,
    finished_at timestamp with time zone,
    CONSTRAINT library_combines_two_libraries CHECK (source_library_id <> target_library_id)
);

CREATE INDEX idx_library_combines_target ON public.library_combines (target_library_id);
CREATE INDEX idx_library_combines_unfinished ON public.library_combines (source_library_id) WHERE finished_at IS NULL;
CREATE INDEX idx_library_combines_created_by ON public.library_combines (created_by) WHERE created_by IS NOT NULL;

-- An access list that names exactly one of the two libraries loses it. Someone
-- who may see only one of them would otherwise get the books of the other. The
-- list may end up empty, which means none.
--
-- The combine starts and ends while no transaction has written to these tables
-- without committing (librarycombine.Begin and finishTx), so every write is
-- judged by the start, by this trigger, or by the end.
-- +goose StatementBegin
CREATE FUNCTION public.keep_combining_libraries_together() RETURNS trigger
    LANGUAGE plpgsql AS $$
DECLARE
    pair record;
BEGIN
    FOR pair IN SELECT c.source_library_id AS source, c.target_library_id AS target
                FROM public.library_combines c WHERE c.finished_at IS NULL LOOP
        -- Unlike = ANY, @> is never null when the list has null entries.
        IF (NEW.library_ids @> ARRAY[pair.source]) <> (NEW.library_ids @> ARRAY[pair.target]) THEN
            NEW.library_ids := array_remove(array_remove(NEW.library_ids, pair.source), pair.target);
        END IF;
    END LOOP;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER users_keep_combining_libraries_together
    BEFORE INSERT OR UPDATE OF library_ids ON public.users
    FOR EACH ROW WHEN (NEW.library_ids IS NOT NULL)
    EXECUTE FUNCTION public.keep_combining_libraries_together();
CREATE TRIGGER access_groups_keep_combining_libraries_together
    BEFORE INSERT OR UPDATE OF library_ids ON public.access_groups
    FOR EACH ROW WHEN (NEW.library_ids IS NOT NULL)
    EXECUTE FUNCTION public.keep_combining_libraries_together();
CREATE TRIGGER invitations_keep_combining_libraries_together
    BEFORE INSERT OR UPDATE OF library_ids ON public.invitations
    FOR EACH ROW WHEN (NEW.library_ids IS NOT NULL)
    EXECUTE FUNCTION public.keep_combining_libraries_together();

-- A profile's list has a row for each library, written one after another, so it
-- is judged when the transaction commits. A row that went to another profile
-- changes two lists.
-- +goose StatementBegin
CREATE FUNCTION public.keep_combining_libraries_together_for_profile() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM public.user_profile_allowed_libraries one
    USING public.library_combines c
    WHERE c.finished_at IS NULL
      AND (one.user_id, one.profile_id) IN ((OLD.user_id, OLD.profile_id), (NEW.user_id, NEW.profile_id))
      AND one.library_id IN (c.source_library_id, c.target_library_id)
      AND NOT EXISTS (
          SELECT 1 FROM public.user_profile_allowed_libraries other
          WHERE other.user_id = one.user_id AND other.profile_id = one.profile_id
            AND other.library_id IN (c.source_library_id, c.target_library_id)
            AND other.library_id <> one.library_id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER user_profile_allowed_libraries_keep_combining_together
    AFTER INSERT OR UPDATE OR DELETE ON public.user_profile_allowed_libraries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    EXECUTE FUNCTION public.keep_combining_libraries_together_for_profile();

-- Only the job changes what the preview showed of the two libraries. It names
-- its row in silo.combining. Anyone else gets SL409 (catalog.ErrLibraryCombining).
-- The first argument is the column with the library's ID. The others, if any, are
-- the columns that count. As names they do not tie the table to this trigger.
-- +goose StatementBegin
CREATE FUNCTION public.refuse_change_of_combining_library() RETURNS trigger
    LANGUAGE plpgsql AS $$
DECLARE
    before_id bigint := to_jsonb(OLD) ->> TG_ARGV[0];
    after_id bigint := to_jsonb(NEW) ->> TG_ARGV[0];
BEGIN
    IF TG_OP = 'UPDATE' AND TG_NARGS > 1 AND NOT EXISTS (
        SELECT 1 FROM unnest(TG_ARGV[1:]) AS counts(name)
        WHERE to_jsonb(OLD) -> counts.name IS DISTINCT FROM to_jsonb(NEW) -> counts.name) THEN
        RETURN NEW;
    END IF;
    -- Waits for a combine that is starting.
    PERFORM 1 FROM public.media_folders f WHERE f.id IN (before_id, after_id) FOR KEY SHARE;
    IF EXISTS (
        SELECT 1 FROM public.library_combines c
        WHERE c.finished_at IS NULL
          AND c.id::text IS DISTINCT FROM current_setting('silo.combining', true)
          AND (c.source_library_id IN (before_id, after_id) OR c.target_library_id IN (before_id, after_id))
    ) THEN
        RAISE EXCEPTION 'library % is being combined with another', COALESCE(before_id, after_id)
            USING ERRCODE = 'SL409';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- What scans note about a library, and its place among the others, may change.
CREATE TRIGGER media_folders_refuse_change_while_combining
    BEFORE UPDATE OR DELETE ON public.media_folders
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change_of_combining_library(
        'id', 'type', 'name', 'enabled', 'book_formats', 'metadata_language', 'auto_translate_metadata', 'realtime_monitoring', 'poster_path');
CREATE TRIGGER media_folder_paths_refuse_change_while_combining
    BEFORE INSERT OR UPDATE OR DELETE ON public.media_folder_paths
    FOR EACH ROW EXECUTE FUNCTION public.refuse_change_of_combining_library('media_folder_id');
-- An installed plugin, and every start of the server, adds its providers to all
-- chains. That may go on, as may the end of a plugin's rows with the plugin.
CREATE TRIGGER library_provider_chains_refuse_change_while_combining
    BEFORE UPDATE OR DELETE ON public.library_provider_chains
    FOR EACH ROW WHEN (pg_trigger_depth() = 0)
    EXECUTE FUNCTION public.refuse_change_of_combining_library('media_folder_id');

-- +goose Down
DROP TRIGGER IF EXISTS library_provider_chains_refuse_change_while_combining ON public.library_provider_chains;
DROP TRIGGER IF EXISTS media_folder_paths_refuse_change_while_combining ON public.media_folder_paths;
DROP TRIGGER IF EXISTS media_folders_refuse_change_while_combining ON public.media_folders;
DROP FUNCTION IF EXISTS public.refuse_change_of_combining_library();
DROP TRIGGER IF EXISTS user_profile_allowed_libraries_keep_combining_together ON public.user_profile_allowed_libraries;
DROP FUNCTION IF EXISTS public.keep_combining_libraries_together_for_profile();
DROP TRIGGER IF EXISTS invitations_keep_combining_libraries_together ON public.invitations;
DROP TRIGGER IF EXISTS access_groups_keep_combining_libraries_together ON public.access_groups;
DROP TRIGGER IF EXISTS users_keep_combining_libraries_together ON public.users;
DROP FUNCTION IF EXISTS public.keep_combining_libraries_together();
DROP TABLE IF EXISTS public.library_combines;
