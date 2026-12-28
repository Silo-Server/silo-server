-- +goose Up
-- Live TV channels (docs/architecture/tv-live-contract.md): what a tuner or
-- playlist source needs beside the row every source has, where a channel's
-- stream address is kept, and guide sources with the channels each lists.
-- Nothing reads these until the live core's slices land; the tables and
-- columns are the contract those slices build against.
--
-- Live sessions, ingest ownership and slot counts are not tables: they live
-- in process memory or shared state and expire by themselves.

-- How a source is reached, encrypted whole (secret.RowAAD of this table,
-- column config_ciphertext and the row id). config_generation counts changes
-- of it: a connection pool, an ingest and a stored locator belong to one.
ALTER TABLE tv_sources
    ADD COLUMN config_ciphertext text NOT NULL DEFAULT '',
    ADD COLUMN config_generation bigint NOT NULL DEFAULT 0,
    -- Upstream connections the source allows at once; a tuner's tuner count.
    ADD COLUMN stream_limit integer NOT NULL DEFAULT 1,
    ADD COLUMN number_mode text NOT NULL DEFAULT 'source',
    -- 0 refreshes only when an administrator asks.
    ADD COLUMN refresh_interval_seconds integer NOT NULL DEFAULT 21600,
    -- A tuner's own id; empty for every other source.
    ADD COLUMN device_id text NOT NULL DEFAULT '',
    ADD COLUMN status text NOT NULL DEFAULT 'never_refreshed',
    -- Why the last refresh failed: a code, never text from the source.
    ADD COLUMN status_code text NOT NULL DEFAULT '',
    ADD COLUMN last_refresh_at timestamptz,
    ADD CONSTRAINT tv_sources_stream_limit_check CHECK (stream_limit BETWEEN 1 AND 64),
    ADD CONSTRAINT tv_sources_number_mode_check CHECK (number_mode IN ('source', 'ignore')),
    ADD CONSTRAINT tv_sources_refresh_interval_check CHECK (refresh_interval_seconds = 0 OR refresh_interval_seconds BETWEEN 900 AND 604800),
    ADD CONSTRAINT tv_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed'));

-- One source per tuner device.
CREATE UNIQUE INDEX tv_sources_device_idx ON tv_sources (device_id) WHERE device_id <> '';

-- A guide document an operator supplies. published_generation is the config
-- generation whose programs are in the timeline now.
CREATE TABLE tv_epg_sources (
    id text PRIMARY KEY,
    name text NOT NULL,
    enabled boolean NOT NULL DEFAULT false,
    config_ciphertext text NOT NULL DEFAULT '',
    config_generation bigint NOT NULL DEFAULT 0,
    published_generation bigint NOT NULL DEFAULT 0,
    refresh_interval_seconds integer NOT NULL DEFAULT 43200,
    status text NOT NULL DEFAULT 'never_refreshed',
    status_code text NOT NULL DEFAULT '',
    last_refresh_at timestamptz,
    channel_count integer NOT NULL DEFAULT 0,
    program_count integer NOT NULL DEFAULT 0,
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_epg_sources_refresh_interval_check CHECK (refresh_interval_seconds = 0 OR refresh_interval_seconds BETWEEN 900 AND 604800),
    CONSTRAINT tv_epg_sources_status_check CHECK (status IN ('never_refreshed', 'ok', 'failed'))
);

-- The channels a guide document listed at its last refresh, for mapping.
-- Rebuilt by every refresh.
CREATE TABLE tv_epg_source_channels (
    epg_source_id text NOT NULL REFERENCES tv_epg_sources (id) ON DELETE CASCADE,
    channel_key text NOT NULL,
    display_names text[] NOT NULL DEFAULT '{}',
    icon_ciphertext text NOT NULL DEFAULT '',
    PRIMARY KEY (epg_source_id, channel_key)
);

-- What a refresh read of a live channel, beside the fields viewers get
-- (number, name, enabled), which an administrator may have set: a refresh
-- writes name and number only where the matching *_overridden is false.
-- A scheduled channel leaves all of these at their defaults.
ALTER TABLE tv_channels
    -- Which attribute source_channel_id was made from.
    ADD COLUMN key_method text NOT NULL DEFAULT '',
    ADD COLUMN source_name text NOT NULL DEFAULT '',
    ADD COLUMN source_number text NOT NULL DEFAULT '',
    ADD COLUMN source_group text NOT NULL DEFAULT '',
    ADD COLUMN name_overridden boolean NOT NULL DEFAULT false,
    ADD COLUMN number_overridden boolean NOT NULL DEFAULT false,
    -- The id a guide document knows the channel by; several may share one.
    ADD COLUMN guide_id text NOT NULL DEFAULT '',
    ADD COLUMN last_seen_at timestamptz,
    ADD COLUMN video_codec text NOT NULL DEFAULT '',
    ADD COLUMN audio_codec text NOT NULL DEFAULT '',
    ADD COLUMN unsupported_reason text NOT NULL DEFAULT '',
    -- The channel's place in guide data: at most one guide source.
    ADD COLUMN guide_source_id text REFERENCES tv_epg_sources (id) ON DELETE SET NULL,
    ADD COLUMN guide_channel_key text NOT NULL DEFAULT '',
    ADD COLUMN guide_match text NOT NULL DEFAULT 'none',
    -- Length of the slots published when the channel has no guide data.
    ADD COLUMN placeholder_seconds integer NOT NULL DEFAULT 3600,
    ADD CONSTRAINT tv_channels_guide_match_check CHECK (guide_match IN ('override', 'guide_id', 'name', 'none', 'off')),
    ADD CONSTRAINT tv_channels_placeholder_check CHECK (placeholder_seconds = 0 OR placeholder_seconds BETWEEN 60 AND 86400),
    -- A scheduled channel's programs are its schedule: it has no place in
    -- guide data.
    ADD CONSTRAINT tv_channels_scheduled_guide_check CHECK (
        source_id <> 'scheduled' OR (guide_match = 'none' AND guide_source_id IS NULL AND guide_channel_key = ''));

CREATE INDEX tv_channels_guide_source_idx ON tv_channels (guide_source_id) WHERE guide_source_id IS NOT NULL;

-- A live channel's stream and logo addresses, encrypted, apart from the
-- lineup row so that a backup carries the lineup and never an address. A
-- refresh writes them under the source's config generation.
CREATE TABLE tv_channel_locators (
    channel_id text PRIMARY KEY REFERENCES tv_channels (id) ON DELETE CASCADE,
    locator_ciphertext text NOT NULL DEFAULT '',
    logo_ciphertext text NOT NULL DEFAULT '',
    config_generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Which guide source and generation published a program. NULL for a
-- scheduled slot and for a placeholder.
ALTER TABLE tv_epg_programs
    ADD COLUMN epg_source_id text REFERENCES tv_epg_sources (id) ON DELETE CASCADE,
    ADD COLUMN epg_generation bigint;

CREATE INDEX tv_epg_programs_epg_source_idx ON tv_epg_programs (epg_source_id) WHERE epg_source_id IS NOT NULL;

-- +goose Down
-- The older server knows no way to reach a tuner or a playlist: it would
-- list their channels and play none. So going down removes live sources,
-- and with them their channels, programs, favorites and places in
-- collections (all by cascade), and every program a guide source published.
-- This is not kept anywhere: migrating up again starts with no live source,
-- and an administrator adds them again. Scheduled channels are untouched.
DELETE FROM tv_sources WHERE kind <> 'scheduled';

DROP INDEX tv_epg_programs_epg_source_idx;
DELETE FROM tv_epg_programs WHERE origin <> 'scheduled';
ALTER TABLE tv_epg_programs
    DROP COLUMN epg_generation,
    DROP COLUMN epg_source_id;

DROP TABLE tv_channel_locators;

DROP INDEX tv_channels_guide_source_idx;
ALTER TABLE tv_channels
    DROP CONSTRAINT tv_channels_scheduled_guide_check,
    DROP CONSTRAINT tv_channels_placeholder_check,
    DROP CONSTRAINT tv_channels_guide_match_check,
    DROP COLUMN placeholder_seconds,
    DROP COLUMN guide_match,
    DROP COLUMN guide_channel_key,
    DROP COLUMN guide_source_id,
    DROP COLUMN unsupported_reason,
    DROP COLUMN audio_codec,
    DROP COLUMN video_codec,
    DROP COLUMN last_seen_at,
    DROP COLUMN guide_id,
    DROP COLUMN number_overridden,
    DROP COLUMN name_overridden,
    DROP COLUMN source_group,
    DROP COLUMN source_number,
    DROP COLUMN source_name,
    DROP COLUMN key_method;

DROP TABLE tv_epg_source_channels;
DROP TABLE tv_epg_sources;

DROP INDEX tv_sources_device_idx;
ALTER TABLE tv_sources
    DROP CONSTRAINT tv_sources_status_check,
    DROP CONSTRAINT tv_sources_refresh_interval_check,
    DROP CONSTRAINT tv_sources_number_mode_check,
    DROP CONSTRAINT tv_sources_stream_limit_check,
    DROP COLUMN last_refresh_at,
    DROP COLUMN status_code,
    DROP COLUMN status,
    DROP COLUMN device_id,
    DROP COLUMN refresh_interval_seconds,
    DROP COLUMN number_mode,
    DROP COLUMN stream_limit,
    DROP COLUMN config_generation,
    DROP COLUMN config_ciphertext;
