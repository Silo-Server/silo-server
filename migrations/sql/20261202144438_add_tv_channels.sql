-- +goose Up
-- TV channels (docs/architecture/tv-channels.md): sources, the channels they
-- carry, each channel's program timeline, and the rule that generates a
-- scheduled channel's timeline from the library.

-- Where channels come from. This step has one source, the built-in scheduled
-- one inserted below; tuner and playlist sources arrive with live ingest.
CREATE TABLE tv_sources (
    id text PRIMARY KEY,
    kind text NOT NULL,
    name text NOT NULL,
    enabled boolean NOT NULL DEFAULT true,
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_sources_kind_check CHECK (kind IN ('scheduled', 'tuner', 'playlist'))
);

-- There is one scheduled source.
CREATE UNIQUE INDEX tv_sources_one_scheduled_idx ON tv_sources ((true)) WHERE kind = 'scheduled';

-- Every scheduled channel belongs to this source (tv.ScheduledSourceID).
INSERT INTO tv_sources (id, kind, name) VALUES ('scheduled', 'scheduled', 'Scheduled channels');

-- One row a viewer can tune. A channel's identity is its id: number is a
-- display string and deliberately not unique, since two sources can carry the
-- same number and a profile may later get its own numbering.
-- source_channel_id is the source's own key for the channel; a scheduled
-- channel uses its id.
CREATE TABLE tv_channels (
    id text PRIMARY KEY,
    source_id text NOT NULL REFERENCES tv_sources (id) ON DELETE CASCADE,
    source_channel_id text NOT NULL,
    number text NOT NULL DEFAULT '',
    name text NOT NULL,
    callsign text NOT NULL DEFAULT '',
    enabled boolean NOT NULL DEFAULT true,
    -- false once the source stops listing the channel.
    present boolean NOT NULL DEFAULT true,
    tags text[] NOT NULL DEFAULT '{}',
    content_rating text NOT NULL DEFAULT '',
    artwork_ref text NOT NULL DEFAULT '',
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_channels_source_channel_key UNIQUE (source_id, source_channel_id)
);

-- One slot on a channel's timeline. A scheduled slot plays file_id; when the
-- file leaves the library its slots go with it and the next schedule run
-- fills the gap.
CREATE TABLE tv_epg_programs (
    id text PRIMARY KEY,
    channel_id text NOT NULL REFERENCES tv_channels (id) ON DELETE CASCADE,
    start_at timestamptz NOT NULL,
    end_at timestamptz NOT NULL,
    title text NOT NULL DEFAULT '',
    subtitle text NOT NULL DEFAULT '',
    description text NOT NULL DEFAULT '',
    season_number integer,
    episode_number integer,
    categories text[] NOT NULL DEFAULT '{}',
    icon_artwork_ref text NOT NULL DEFAULT '',
    rating text NOT NULL DEFAULT '',
    is_live boolean NOT NULL DEFAULT false,
    is_new boolean NOT NULL DEFAULT false,
    origin text NOT NULL,
    file_id bigint REFERENCES media_files (id) ON DELETE CASCADE,
    CONSTRAINT tv_epg_programs_time_check CHECK (end_at > start_at),
    CONSTRAINT tv_epg_programs_origin_check CHECK (origin IN ('scheduled', 'xmltv', 'placeholder')),
    CONSTRAINT tv_epg_programs_scheduled_file_check CHECK (origin <> 'scheduled' OR file_id IS NOT NULL),
    CONSTRAINT tv_epg_programs_channel_start_key UNIQUE (channel_id, start_at)
);

-- Retention prunes by end time.
CREATE INDEX tv_epg_programs_end_at_idx ON tv_epg_programs (end_at, id);
-- Deleting a media file looks up its slots through the foreign key.
CREATE INDEX tv_epg_programs_file_id_idx ON tv_epg_programs (file_id) WHERE file_id IS NOT NULL;

-- The rule that generates a scheduled channel's timeline: a selector over the
-- catalog, an ordering, a seed and the time the timeline starts from.
CREATE TABLE tv_virtual_rules (
    channel_id text PRIMARY KEY REFERENCES tv_channels (id) ON DELETE CASCADE,
    selector jsonb NOT NULL DEFAULT '{}'::jsonb,
    ordering text NOT NULL,
    seed bigint NOT NULL,
    anchor_at timestamptz NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    CONSTRAINT tv_virtual_rules_ordering_check CHECK (ordering IN ('shuffle', 'aired', 'added')),
    CONSTRAINT tv_virtual_rules_selector_check CHECK (jsonb_typeof(selector) = 'object')
);

-- +goose Down
DROP TABLE tv_virtual_rules;
DROP TABLE tv_epg_programs;
DROP TABLE tv_channels;
DROP TABLE tv_sources;
