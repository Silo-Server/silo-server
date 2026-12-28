-- +goose Up
-- TV channel collections and each profile's TV state
-- (docs/architecture/tv-channels.md): an administrator's named groups of
-- channels, and per profile its favorite channels, the collections it has
-- hidden, and the collections an administrator has granted it.

-- A named group of channels. Neither name nor sort_order is unique: both are
-- display values, and a profile may later own collections of its own beside
-- the server-wide ones.
CREATE TABLE tv_collections (
    id text PRIMARY KEY,
    name text NOT NULL,
    -- Where the collection sits among the others; ties fall back to age.
    sort_order integer NOT NULL DEFAULT 0,
    -- How the collection orders its channels: by the position stored in
    -- tv_collection_channels, or by each channel's number or name.
    channel_order text NOT NULL DEFAULT 'manual',
    -- Whether a profile that has made no choice of its own is shown the
    -- collection. It never grants access: a child profile needs a grant, and
    -- library policy decides each scheduled slot.
    default_visible boolean NOT NULL DEFAULT true,
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_collections_channel_order_check CHECK (channel_order IN ('manual', 'number', 'name'))
);

-- The channels of a collection, in the administrator's order. A channel can be
-- in several collections. A replacement writes positions 0..n-1; a channel
-- that is deleted leaves a gap, so readers rely on the order only.
CREATE TABLE tv_collection_channels (
    collection_id text NOT NULL REFERENCES tv_collections (id) ON DELETE CASCADE,
    channel_id text NOT NULL REFERENCES tv_channels (id) ON DELETE CASCADE,
    position integer NOT NULL,
    PRIMARY KEY (collection_id, channel_id),
    CONSTRAINT tv_collection_channels_position_key UNIQUE (collection_id, position),
    CONSTRAINT tv_collection_channels_position_check CHECK (position >= 0)
);

-- Deleting a channel looks up its memberships through the foreign key.
CREATE INDEX tv_collection_channels_channel_idx ON tv_collection_channels (channel_id);

-- A profile's favorite channels.
CREATE TABLE tv_profile_favorites (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    channel_id text NOT NULL REFERENCES tv_channels (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, channel_id),
    CONSTRAINT tv_profile_favorites_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE INDEX tv_profile_favorites_channel_idx ON tv_profile_favorites (channel_id);

-- Collections a profile has hidden from its own guide.
CREATE TABLE tv_profile_hidden_collections (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    collection_id text NOT NULL REFERENCES tv_collections (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, collection_id),
    CONSTRAINT tv_profile_hidden_collections_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE INDEX tv_profile_hidden_collections_collection_idx ON tv_profile_hidden_collections (collection_id);

-- Collections an administrator has granted a profile. A child profile sees no
-- channel without one. The grant records who gave it and when; it outlives
-- the granting account.
CREATE TABLE tv_profile_collection_grants (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    collection_id text NOT NULL REFERENCES tv_collections (id) ON DELETE CASCADE,
    granted_by_user_id integer REFERENCES users (id) ON DELETE SET NULL,
    granted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, collection_id),
    CONSTRAINT tv_profile_collection_grants_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE INDEX tv_profile_collection_grants_collection_idx ON tv_profile_collection_grants (collection_id);
CREATE INDEX tv_profile_collection_grants_granted_by_idx ON tv_profile_collection_grants (granted_by_user_id)
    WHERE granted_by_user_id IS NOT NULL;

-- +goose Down
DROP TABLE tv_profile_collection_grants;
DROP TABLE tv_profile_hidden_collections;
DROP TABLE tv_profile_favorites;
DROP TABLE tv_collection_channels;
DROP TABLE tv_collections;
