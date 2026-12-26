-- +goose Up
CREATE TABLE tv_profile_hidden_channels (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    mark_id uuid NOT NULL DEFAULT gen_random_uuid(),
    channel_id text NOT NULL REFERENCES tv_channels (id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, profile_id, channel_id),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);
CREATE INDEX tv_profile_hidden_channels_channel_idx ON tv_profile_hidden_channels (channel_id);

CREATE TABLE tv_profile_lineups (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    show_server_channels boolean NOT NULL DEFAULT true,
    PRIMARY KEY (user_id, profile_id),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);

-- Private schedules stay out of the server's channels and search indexes,
-- including on older servers during a rolling upgrade.
CREATE TABLE tv_personal_channels (
    id text PRIMARY KEY,
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    name text NOT NULL,
    selector jsonb NOT NULL,
    ordering text NOT NULL,
    seed bigint NOT NULL,
    anchor_at timestamptz NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    favorite boolean NOT NULL DEFAULT false,
    build_state text NOT NULL DEFAULT 'pending' CHECK (build_state IN ('pending','ready','needs_attention','failed')),
    progress jsonb,
    schedule_revision bigint NOT NULL DEFAULT 0,
    built_revision bigint NOT NULL DEFAULT 0,
    built_policy text NOT NULL DEFAULT '',
    failures integer NOT NULL DEFAULT 0,
    built_at timestamptz,
    refresh_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);
CREATE INDEX tv_personal_channels_owner_idx ON tv_personal_channels (user_id, profile_id, created_at DESC, id);
CREATE INDEX tv_personal_channels_refresh_idx ON tv_personal_channels (refresh_at);

CREATE TABLE tv_personal_requests (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    request_id uuid NOT NULL,
    deleted_at timestamptz,
    fingerprint bytea NOT NULL,
    channel_id text REFERENCES tv_personal_channels (id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, request_id),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);
CREATE INDEX tv_personal_requests_channel_idx ON tv_personal_requests (channel_id);

CREATE TABLE tv_personal_programs (
    LIKE tv_epg_programs INCLUDING DEFAULTS INCLUDING CONSTRAINTS,
    PRIMARY KEY (id),
    UNIQUE (channel_id, start_at),
    FOREIGN KEY (channel_id) REFERENCES tv_personal_channels (id) ON DELETE CASCADE,
    FOREIGN KEY (file_id) REFERENCES media_files (id) ON DELETE CASCADE,
    CHECK (origin = 'scheduled')
);
CREATE INDEX tv_personal_programs_file_idx ON tv_personal_programs (file_id);

-- An eligibility change and its invalidation must commit together. Revoking
-- a lease prevents a worker that read the old permissions from publishing
-- even if the profile regains access before the next refresh.
-- +goose StatementBegin
CREATE FUNCTION tv_requeue_personal_owner() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    owner_id integer;
    owner_profile text;
    owner_group bigint;
BEGIN
    CASE TG_TABLE_NAME
        WHEN 'users' THEN owner_id := NEW.id;
        WHEN 'user_profiles' THEN owner_id := NEW.user_id; owner_profile := NEW.id;
        WHEN 'access_groups' THEN owner_group := NEW.id;
        WHEN 'user_profile_allowed_libraries' THEN
            IF TG_OP = 'DELETE' THEN
                owner_id := OLD.user_id; owner_profile := OLD.profile_id;
            ELSE
                owner_id := NEW.user_id; owner_profile := NEW.profile_id;
            END IF;
        WHEN 'tv_access_allowances' THEN
            IF TG_OP = 'DELETE' THEN
                owner_id := OLD.user_id; owner_profile := OLD.profile_id; owner_group := OLD.access_group_id;
            ELSE
                owner_id := NEW.user_id; owner_profile := NEW.profile_id; owner_group := NEW.access_group_id;
            END IF;
    END CASE;
    UPDATE tv_personal_channels c
       SET build_state = 'pending', built_policy = '', built_revision = 0,
           built_at = NULL, refresh_at = now(), failures = 0
     WHERE (c.user_id = owner_id AND (owner_profile IS NULL OR c.profile_id = owner_profile))
        OR (owner_group IS NOT NULL AND c.user_id IN (SELECT id FROM users WHERE access_group_id = owner_group));
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER tv_personal_account_policy AFTER UPDATE ON users
    FOR EACH ROW WHEN ((OLD.access_policy_revision, OLD.access_group_id, OLD.role, OLD.enabled, OLD.max_playback_quality, OLD.library_ids)
        IS DISTINCT FROM (NEW.access_policy_revision, NEW.access_group_id, NEW.role, NEW.enabled, NEW.max_playback_quality, NEW.library_ids))
    EXECUTE FUNCTION tv_requeue_personal_owner();
CREATE TRIGGER tv_personal_profile_policy AFTER UPDATE ON user_profiles
    FOR EACH ROW WHEN ((OLD.is_child, OLD.library_restrictions_enabled, OLD.max_content_rating, OLD.max_playback_quality, OLD.max_advisory_age, OLD.require_advisory_age)
        IS DISTINCT FROM (NEW.is_child, NEW.library_restrictions_enabled, NEW.max_content_rating, NEW.max_playback_quality, NEW.max_advisory_age, NEW.require_advisory_age))
    EXECUTE FUNCTION tv_requeue_personal_owner();
CREATE TRIGGER tv_personal_group_policy AFTER UPDATE ON access_groups
    FOR EACH ROW WHEN ((OLD.max_playback_quality, OLD.library_ids) IS DISTINCT FROM (NEW.max_playback_quality, NEW.library_ids))
    EXECUTE FUNCTION tv_requeue_personal_owner();
CREATE TRIGGER tv_personal_profile_libraries AFTER INSERT OR DELETE ON user_profile_allowed_libraries
    FOR EACH ROW EXECUTE FUNCTION tv_requeue_personal_owner();
CREATE TRIGGER tv_personal_allow_granted AFTER INSERT ON tv_access_allowances
    FOR EACH ROW WHEN (NEW.target = 'all') EXECUTE FUNCTION tv_requeue_personal_owner();
CREATE TRIGGER tv_personal_allow_revoked AFTER DELETE ON tv_access_allowances
    FOR EACH ROW WHEN (OLD.target = 'all') EXECUTE FUNCTION tv_requeue_personal_owner();

-- +goose Down
DROP TRIGGER tv_personal_allow_revoked ON tv_access_allowances;
DROP TRIGGER tv_personal_allow_granted ON tv_access_allowances;
DROP TRIGGER tv_personal_profile_libraries ON user_profile_allowed_libraries;
DROP TRIGGER tv_personal_group_policy ON access_groups;
DROP TRIGGER tv_personal_profile_policy ON user_profiles;
DROP TRIGGER tv_personal_account_policy ON users;
DROP FUNCTION tv_requeue_personal_owner();
DROP TABLE tv_personal_programs, tv_personal_requests, tv_personal_channels,
    tv_profile_lineups, tv_profile_hidden_channels;
