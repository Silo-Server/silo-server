-- +goose Up
-- Which request system runs, and what it last said about itself. No row
-- values name an installation: a reinstalled plugin carries on. Without an
-- active system the built-in one runs, which is what an upgrade starts with.
CREATE TABLE request_system_settings (
    id boolean PRIMARY KEY DEFAULT true,
    plugin_id text,
    capability_id text,
    -- An administrator lets the plugin see requesters' email addresses.
    share_requester_email boolean NOT NULL DEFAULT false,
    -- From the plugin's last description, so pages need not start it.
    media_types text[] NOT NULL DEFAULT '{}',
    ready boolean NOT NULL DEFAULT false,
    problem text NOT NULL DEFAULT '',
    described_at timestamptz,
    revision bigint NOT NULL DEFAULT 1,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT request_system_settings_singleton CHECK (id),
    CONSTRAINT request_system_settings_active_check CHECK ((plugin_id IS NULL) = (capability_id IS NULL))
);
INSERT INTO request_system_settings (id) VALUES (true);

-- +goose Down
DROP TABLE request_system_settings;
