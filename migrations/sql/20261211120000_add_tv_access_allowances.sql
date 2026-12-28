-- +goose Up
-- Live TV access (contract amendment 31). An allowance lets a subject reach
-- a target's channels while tv.access_mode is restricted. The subject is an
-- access group, an account (user_id alone), or one profile (user_id and
-- profile_id). The target is every channel ('all'), a live source's
-- channels ('source'), one group of a source as the source stores its text
-- ('source_group', compared byte for byte, as a linked collection's
-- follow_group is), or a collection's. A profile's collection allowance is
-- what a collection grant was, and the grants are copied here.
--
-- tv_profile_collection_grants stays for this release: a server of the
-- build before, still running during a rolling update, reads and writes
-- it. Two triggers keep it equal to the profiles' collection allowances,
-- each way, so a grant either build writes is seen by both. A later
-- migration drops the table and the triggers, once no server of a build
-- before this one can be running.
--
-- Every reference but the group's text is a foreign key that deletes the
-- allowance with what it names. A group a source stops listing keeps its
-- allowances, and they reach its channels again when the source lists a
-- group of exactly that text.
CREATE TABLE tv_access_allowances (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    access_group_id bigint REFERENCES access_groups (id) ON DELETE CASCADE,
    user_id integer REFERENCES users (id) ON DELETE CASCADE,
    profile_id text,
    target text NOT NULL CHECK (target IN ('all', 'source', 'source_group', 'collection')),
    source_id text REFERENCES tv_sources (id) ON DELETE CASCADE,
    source_group text COLLATE "C" CHECK (octet_length(source_group) BETWEEN 1 AND 1000),
    collection_id text REFERENCES tv_collections (id) ON DELETE CASCADE,
    granted_by_user_id integer REFERENCES users (id) ON DELETE SET NULL,
    granted_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_access_allowances_subject_shape_check CHECK (
        (access_group_id IS NOT NULL AND user_id IS NULL AND profile_id IS NULL)
        OR (access_group_id IS NULL AND user_id IS NOT NULL)),
    CONSTRAINT tv_access_allowances_target_shape_check CHECK (
        (target = 'all' AND source_id IS NULL AND source_group IS NULL AND collection_id IS NULL)
        OR (target = 'source' AND source_id IS NOT NULL AND source_group IS NULL AND collection_id IS NULL)
        OR (target = 'source_group' AND source_id IS NOT NULL AND source_group IS NOT NULL AND collection_id IS NULL)
        OR (target = 'collection' AND source_id IS NULL AND source_group IS NULL AND collection_id IS NOT NULL)),
    CONSTRAINT tv_access_allowances_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);

-- One allowance of a target a subject.
CREATE UNIQUE INDEX tv_access_allowances_subject_target_key ON tv_access_allowances (
    COALESCE(access_group_id, 0), COALESCE(user_id, 0), COALESCE(profile_id, ''), target,
    COALESCE(source_id, ''), COALESCE(source_group, ''), COALESCE(collection_id, ''));

-- A profile's read finds its account's, its group's and its own.
CREATE INDEX tv_access_allowances_user_idx ON tv_access_allowances (user_id, profile_id) WHERE user_id IS NOT NULL;
CREATE INDEX tv_access_allowances_group_idx ON tv_access_allowances (access_group_id) WHERE access_group_id IS NOT NULL;
-- Who reaches a source or a collection; and the deletes the foreign keys make.
CREATE INDEX tv_access_allowances_source_idx ON tv_access_allowances (source_id) WHERE source_id IS NOT NULL;
CREATE INDEX tv_access_allowances_collection_idx ON tv_access_allowances (collection_id) WHERE collection_id IS NOT NULL;
CREATE INDEX tv_access_allowances_granted_by_idx ON tv_access_allowances (granted_by_user_id)
    WHERE granted_by_user_id IS NOT NULL;

-- Wait for edits from the previous build before copying its grants.
-- Hold off further writes until the synchronization triggers commit.
LOCK TABLE public.tv_profile_collection_grants IN SHARE ROW EXCLUSIVE MODE;

INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id, granted_by_user_id, granted_at)
SELECT user_id, profile_id, 'collection', collection_id, granted_by_user_id, granted_at
FROM tv_profile_collection_grants;

-- A grant written by a server of the build before becomes the profile's
-- collection allowance, and one it removes goes. The copy a trigger makes
-- fires the other trigger one level deeper, which stops there. A change
-- that keeps the row's profile and collection (deleting the admin who gave
-- it nulls its giver) changes the copy in place, so the allowance keeps its
-- id. A copy that is there already stays (ON CONFLICT DO NOTHING).
-- +goose StatementBegin
CREATE FUNCTION public.tv_grants_to_allowances()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF pg_trigger_depth() > 1 THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND (OLD.user_id, OLD.profile_id, OLD.collection_id) = (NEW.user_id, NEW.profile_id, NEW.collection_id) THEN
        UPDATE public.tv_access_allowances
        SET granted_by_user_id = NEW.granted_by_user_id, granted_at = NEW.granted_at
        WHERE user_id = NEW.user_id AND profile_id = NEW.profile_id
          AND target = 'collection' AND collection_id = NEW.collection_id;
        RETURN NULL;
    END IF;
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        DELETE FROM public.tv_access_allowances
        WHERE user_id = OLD.user_id AND profile_id = OLD.profile_id
          AND target = 'collection' AND collection_id = OLD.collection_id;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        INSERT INTO public.tv_access_allowances (user_id, profile_id, target, collection_id, granted_by_user_id, granted_at)
        VALUES (NEW.user_id, NEW.profile_id, 'collection', NEW.collection_id, NEW.granted_by_user_id, NEW.granted_at)
        ON CONFLICT DO NOTHING;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tv_profile_collection_grants_to_allowances
    AFTER INSERT OR UPDATE OR DELETE ON public.tv_profile_collection_grants
    FOR EACH ROW
    EXECUTE FUNCTION public.tv_grants_to_allowances();

-- A profile's collection allowance this build writes is the grant a server
-- of the build before reads; one changed in place changes the grant in place.
-- +goose StatementBegin
CREATE FUNCTION public.tv_allowances_to_grants()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF pg_trigger_depth() > 1 THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.profile_id IS NOT NULL AND OLD.target = 'collection'
        AND (OLD.user_id, OLD.profile_id, OLD.target, OLD.collection_id) IS NOT DISTINCT FROM (NEW.user_id, NEW.profile_id, NEW.target, NEW.collection_id) THEN
        UPDATE public.tv_profile_collection_grants
        SET granted_by_user_id = NEW.granted_by_user_id, granted_at = NEW.granted_at
        WHERE user_id = NEW.user_id AND profile_id = NEW.profile_id AND collection_id = NEW.collection_id;
        RETURN NULL;
    END IF;
    IF TG_OP IN ('UPDATE', 'DELETE') AND OLD.profile_id IS NOT NULL AND OLD.target = 'collection' THEN
        DELETE FROM public.tv_profile_collection_grants
        WHERE user_id = OLD.user_id AND profile_id = OLD.profile_id AND collection_id = OLD.collection_id;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') AND NEW.profile_id IS NOT NULL AND NEW.target = 'collection' THEN
        INSERT INTO public.tv_profile_collection_grants (user_id, profile_id, collection_id, granted_by_user_id, granted_at)
        VALUES (NEW.user_id, NEW.profile_id, NEW.collection_id, NEW.granted_by_user_id, NEW.granted_at)
        ON CONFLICT (user_id, profile_id, collection_id) DO NOTHING;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tv_access_allowances_to_grants
    AFTER INSERT OR UPDATE OR DELETE ON public.tv_access_allowances
    FOR EACH ROW
    EXECUTE FUNCTION public.tv_allowances_to_grants();

-- +goose Down
-- The grants hold every profile collection allowance already. Every other
-- allowance (a group's, an account's, a profile's of all, a source or a
-- group) has no place before this migration and is lost. The tv.access_mode
-- setting stays: the build before reads no such setting, and
-- this build reads it again if the migration runs up again.
DROP TRIGGER IF EXISTS tv_access_allowances_to_grants ON public.tv_access_allowances;
DROP TRIGGER IF EXISTS tv_profile_collection_grants_to_allowances ON public.tv_profile_collection_grants;
DROP FUNCTION IF EXISTS public.tv_allowances_to_grants();
DROP FUNCTION IF EXISTS public.tv_grants_to_allowances();
DROP TABLE tv_access_allowances;
