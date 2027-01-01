-- +goose Up
-- Live access: what a group, an account or a limited profile may watch
-- (docs/architecture/tv-live-access.md). Nothing reads these yet. The
-- release that starts to converts tv_access_allowances into them first.

-- Everything this changes is locked before anything is changed. Each try
-- waits a moment only and then lets go of what it got: a refresh or an edit
-- that is running must neither deadlock with this nor leave every read of
-- users waiting behind it.
-- +goose StatementBegin
DO $$
DECLARE
    previous_timeout text := current_setting('lock_timeout');
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            SET LOCAL lock_timeout = '100ms';
            LOCK TABLE public.users, public.access_groups IN ACCESS EXCLUSIVE MODE;
            LOCK TABLE public.user_profiles, public.tv_sources, public.tv_collections, public.tv_channels IN SHARE ROW EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    PERFORM set_config('lock_timeout', previous_timeout, true);
END;
$$;
-- +goose StatementEnd

-- A group has all channels, only its chosen ones (tv_access_targets), or
-- none. An account's own setting replaces its group's; null follows the group,
-- and an account with neither has no channels. access.GroupStore starts a new
-- group with the virtual channels; the default gives nothing away.
ALTER TABLE public.access_groups
    ADD COLUMN live_access text NOT NULL DEFAULT 'none'
        CONSTRAINT access_groups_live_access_check CHECK (live_access IN ('all', 'chosen', 'none'));
ALTER TABLE public.users
    ADD COLUMN live_access text
        CONSTRAINT users_live_access_check CHECK (live_access IN ('all', 'chosen', 'none'));

-- What a subject has chosen. The subject is an access group, an account
-- (user_id alone), or one profile (user_id and profile_id). A profile's count
-- only while it is limited: a child, or one with a rating limit or a
-- required advisory age.
CREATE TABLE public.tv_access_targets (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    access_group_id bigint REFERENCES public.access_groups (id) ON DELETE CASCADE,
    user_id integer REFERENCES public.users (id) ON DELETE CASCADE,
    profile_id text,
    target text NOT NULL,
    source_id text REFERENCES public.tv_sources (id) ON DELETE CASCADE,
    -- The group's text as the source stores it, compared byte for byte.
    source_group text COLLATE "C" CHECK (octet_length(source_group) BETWEEN 1 AND 1000),
    collection_id text REFERENCES public.tv_collections (id) ON DELETE CASCADE,
    channel_id text REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    -- Reaches channels, but opens no program without a rating or an advisory
    -- age: what the profile had before the conversion, kept as strict.
    strict boolean NOT NULL DEFAULT false,
    granted_by_user_id integer REFERENCES public.users (id) ON DELETE SET NULL,
    granted_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_access_targets_subject_check CHECK (
        (access_group_id IS NOT NULL AND user_id IS NULL AND profile_id IS NULL)
        OR (access_group_id IS NULL AND user_id IS NOT NULL)),
    CONSTRAINT tv_access_targets_shape_check CHECK (CASE target
        WHEN 'virtual' THEN num_nonnulls(source_id, source_group, collection_id, channel_id) = 0
        WHEN 'source' THEN source_id IS NOT NULL AND num_nonnulls(source_group, collection_id, channel_id) = 0
        WHEN 'source_group' THEN source_id IS NOT NULL AND source_group IS NOT NULL AND num_nonnulls(collection_id, channel_id) = 0
        WHEN 'collection' THEN collection_id IS NOT NULL AND num_nonnulls(source_id, source_group, channel_id) = 0
        WHEN 'channel' THEN channel_id IS NOT NULL AND num_nonnulls(source_id, source_group, collection_id) = 0
        ELSE false END),
    CONSTRAINT tv_access_targets_profile_kind_check CHECK (profile_id IS NULL OR target IN ('collection', 'channel')),
    CONSTRAINT tv_access_targets_strict_check CHECK (NOT strict OR profile_id IS NOT NULL),
    CONSTRAINT tv_access_targets_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES public.user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX tv_access_targets_subject_target_key ON public.tv_access_targets (
    COALESCE(access_group_id, 0), COALESCE(user_id, 0), COALESCE(profile_id, ''), target,
    COALESCE(source_id, ''), COALESCE(source_group, ''), COALESCE(collection_id, ''), COALESCE(channel_id, ''));
CREATE INDEX tv_access_targets_user_idx ON public.tv_access_targets (user_id, profile_id) WHERE user_id IS NOT NULL;
CREATE INDEX tv_access_targets_group_idx ON public.tv_access_targets (access_group_id) WHERE access_group_id IS NOT NULL;
CREATE INDEX tv_access_targets_source_idx ON public.tv_access_targets (source_id) WHERE source_id IS NOT NULL;
CREATE INDEX tv_access_targets_collection_idx ON public.tv_access_targets (collection_id) WHERE collection_id IS NOT NULL;
CREATE INDEX tv_access_targets_channel_idx ON public.tv_access_targets (channel_id) WHERE channel_id IS NOT NULL;
CREATE INDEX tv_access_targets_granted_by_idx ON public.tv_access_targets (granted_by_user_id) WHERE granted_by_user_id IS NOT NULL;

-- The channels a collection gets from a playlist group that an administrator
-- allowed for limited profiles. One without a row waits for them; everyone
-- else has it at once. A collection's own channels never wait. A row counts
-- only while the channel is in the group it was allowed in, so an answer
-- saved while a refresh moves the channel doesn't follow it.
CREATE TABLE public.tv_collection_allowed (
    collection_id text NOT NULL REFERENCES public.tv_collections (id) ON DELETE CASCADE,
    channel_id text NOT NULL REFERENCES public.tv_channels (id) ON DELETE CASCADE,
    source_group text COLLATE "C" NOT NULL,
    PRIMARY KEY (collection_id, channel_id)
);
CREATE INDEX tv_collection_allowed_channel_idx ON public.tv_collection_allowed (channel_id);

-- An allowed channel changes what lineups hold.
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.tv_collection_allowed
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

-- A channel its source moves to another group was allowed as part of the
-- old one: it waits again, wherever it goes, and also when it comes back.
-- One pass a statement, however many channels a refresh moves.
-- +goose StatementBegin
CREATE FUNCTION public.tv_forget_moved_channels() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- A DELETE, even of no row, would count as a change to every lineup.
    IF EXISTS (SELECT FROM public.tv_collection_allowed a JOIN channels_after n ON n.id = a.channel_id
            WHERE a.source_group IS DISTINCT FROM n.source_group) THEN
        DELETE FROM public.tv_collection_allowed a USING channels_after n
        WHERE n.id = a.channel_id AND a.source_group IS DISTINCT FROM n.source_group;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER tv_channels_moved AFTER UPDATE ON public.tv_channels
    REFERENCING NEW TABLE AS channels_after
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_forget_moved_channels();

-- +goose Down
DROP TRIGGER tv_channels_moved ON public.tv_channels;
DROP FUNCTION public.tv_forget_moved_channels();
DROP TABLE public.tv_collection_allowed;
DROP TABLE public.tv_access_targets;
ALTER TABLE public.users DROP COLUMN live_access;
ALTER TABLE public.access_groups DROP COLUMN live_access;
