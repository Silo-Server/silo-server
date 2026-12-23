-- +goose Up
-- Requests written by a request_system.v1 plugin (internal/requestsystem).
-- Rows name the plugin and its capability, never an installation, so an
-- uninstall leaves them alone and a reinstall finds them again.
CREATE TABLE request_system_records (
    id text PRIMARY KEY,
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    -- The connected app that made it, '' for Silo's own clients. An app sees
    -- and withdraws only what it made.
    app_key_id text NOT NULL DEFAULT '',
    -- Artwork for lists: Silo's own for a movie or series, and for any other
    -- type the address the plugin gave when it found the title.
    poster_path text NOT NULL DEFAULT '',
    image_url text NOT NULL DEFAULT '',
    -- What the plugin said the title is rated, for the types Silo cannot look
    -- up. It is what a profile's rating limit is held against.
    content_rating text NOT NULL DEFAULT '',
    media_type text NOT NULL,
    external_ids jsonb NOT NULL,
    -- One "<media type>:<provider>:<id>" per external ID, for title lookups.
    title_keys text[] NOT NULL,
    name text NOT NULL,
    creator text NOT NULL DEFAULT '',
    year integer NOT NULL,
    seasons integer[] NOT NULL,
    permissions text[] NOT NULL,
    approval text NOT NULL,
    -- The permissions an approver has agreed to. One added later needs its own
    -- approval.
    approved_permissions text[] NOT NULL,
    -- Last revision that changed what a person decides on: the permissions,
    -- the approval, or whether the request is over. Someone who looked at an
    -- older one has to look again.
    decision_revision bigint NOT NULL DEFAULT 1,
    phase text NOT NULL,
    -- When it left waiting for working or done; NULL while it has not.
    started_at timestamptz,
    label text NOT NULL,
    detail text NOT NULL,
    reason text NOT NULL,
    -- Parts and actions, as protojson of a RequestRecord.
    content jsonb NOT NULL,
    -- The keys the plugin gave the record. request_system_keys holds the ones
    -- in force.
    unique_keys text[] NOT NULL,
    due_at timestamptz,
    claim text,
    claimed_until timestamptz,
    -- Private to the plugin. Empty, or a GCM envelope with AAD
    -- RowAAD("request_system_records", "data", "<plugin>:<capability>:<id>").
    data bytea NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT request_system_records_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE,
    -- A title key is read back by its colons.
    CONSTRAINT request_system_records_media_type_check CHECK (media_type ~ '^[a-z0-9._-]{1,64}$'),
    CONSTRAINT request_system_records_phase_check
        CHECK (phase IN ('waiting', 'working', 'done', 'attention', 'ended', 'removed')),
    CONSTRAINT request_system_records_approval_check
        CHECK (approval IN ('not_needed', 'pending', 'granted', 'declined')),
    -- The store refuses these first; this keeps any other writer from
    -- starting a request nobody approved.
    CONSTRAINT request_system_records_unapproved_check
        CHECK (approval NOT IN ('pending', 'declined') OR phase NOT IN ('working', 'done', 'removed'))
);
CREATE INDEX request_system_records_list_idx
    ON request_system_records (plugin_id, capability_id, created_at DESC, id DESC);
CREATE INDEX request_system_records_person_idx
    ON request_system_records (user_id, profile_id, created_at DESC, id DESC);
CREATE INDEX request_system_records_pending_idx
    ON request_system_records (plugin_id, capability_id, created_at DESC, id DESC) WHERE approval = 'pending';
CREATE INDEX request_system_records_due_idx
    ON request_system_records (plugin_id, capability_id, due_at) WHERE due_at IS NOT NULL;
-- fastupdate would make every lookup read the entries waiting to be merged:
-- 100 titles took 35,000 buffer reads instead of 800. Requests are written
-- rarely and their badges are read on every page.
CREATE INDEX request_system_records_title_idx
    ON request_system_records USING gin (title_keys) WITH (fastupdate = off);
CREATE INDEX request_system_records_unique_keys_idx
    ON request_system_records USING gin (unique_keys) WITH (fastupdate = off);

-- The unique keys of open requests. A request that is done, ended or removed
-- has no rows here, so the primary key is the rule "one open request per key".
CREATE TABLE request_system_keys (
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    unique_key text NOT NULL,
    record_id text NOT NULL REFERENCES request_system_records (id) ON DELETE CASCADE,
    PRIMARY KEY (plugin_id, capability_id, unique_key)
);
CREATE INDEX request_system_keys_record_idx ON request_system_keys (record_id);

-- What counts against a permission's limit: one row per request and permission
-- it uses. It has no reference to the request and outlives the profile, so
-- neither a deleted request nor a deleted profile gives its slot back.
CREATE TABLE request_system_usage (
    record_id text NOT NULL,
    permission text NOT NULL,
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    user_id integer NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id text,
    media_type text NOT NULL,
    used_at timestamptz NOT NULL DEFAULT now(),
    -- The requester withdrew it. Ending the request no longer returns the
    -- slot, or requesting and withdrawing could repeat without limit.
    withdrawn boolean NOT NULL DEFAULT false,
    PRIMARY KEY (record_id, permission),
    CONSTRAINT request_system_usage_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE SET NULL (profile_id)
);
CREATE INDEX request_system_usage_person_idx
    ON request_system_usage (user_id, plugin_id, capability_id, media_type, permission, used_at);

-- Actions people took, by the person and their idempotency key: the first
-- result, which a repeated key gets again until expires_at. Who is acting
-- comes from the token alone, which only the plugin call being answered has.
CREATE TABLE request_system_actions (
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    idempotency_key text NOT NULL,
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    app_key_id text NOT NULL DEFAULT '',
    poster_path text NOT NULL DEFAULT '',
    image_url text NOT NULL DEFAULT '',
    content_rating text NOT NULL DEFAULT '',
    -- SHA-256 of the token of the call being answered; NULL once it ended.
    token_hash bytea,
    kind text NOT NULL,
    record_id text NOT NULL,
    -- The revision the person was looking at.
    record_revision bigint NOT NULL,
    title_keys text[] NOT NULL,
    fingerprint bytea NOT NULL,
    -- Until when one server may be answering it.
    lease_until timestamptz NOT NULL,
    commit_digest bytea,
    committed_ids text[],
    -- A serialized RequestActionResponse; NULL until there is an answer.
    response bytea,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (plugin_id, capability_id, user_id, profile_id, idempotency_key),
    CONSTRAINT request_system_actions_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX request_system_actions_token_idx ON request_system_actions (token_hash) WHERE token_hash IS NOT NULL;
CREATE INDEX request_system_actions_expires_idx ON request_system_actions (expires_at);
CREATE INDEX request_system_actions_person_idx ON request_system_actions (user_id, profile_id);

-- +goose Down
DROP TABLE request_system_actions;
DROP TABLE request_system_usage;
DROP TABLE request_system_keys;
DROP TABLE request_system_records;
