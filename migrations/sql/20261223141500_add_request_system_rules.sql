-- +goose Up
-- An administrator's rules for a request_system.v1 plugin
-- (internal/requestsystem/rules): which requests one applies to, and what the
-- plugin then does. Rows name the plugin, never an installation, so an
-- uninstall leaves them alone.
CREATE TABLE request_system_rules (
    id text PRIMARY KEY,
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    media_type text NOT NULL,
    -- The order they are tried in, within a media type.
    position integer NOT NULL,
    name text NOT NULL,
    enabled boolean NOT NULL,
    -- Which requests it applies to, as internal/requests/conditions reads it.
    conditions jsonb NOT NULL,
    -- What it sets, by the field IDs of the plugin's rule form.
    settings jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    revision bigint NOT NULL DEFAULT nextval('request_editor_revision_seq'),
    CONSTRAINT request_system_rules_media_type_check CHECK (media_type ~ '^[a-z0-9._-]{1,64}$')
);
CREATE INDEX request_system_rules_order_idx ON request_system_rules (plugin_id, capability_id, media_type, position);
CREATE TRIGGER request_system_rules_revision BEFORE INSERT OR UPDATE ON request_system_rules
    FOR EACH ROW EXECUTE FUNCTION advance_request_editor_revision();

-- What rules match the title on (conditions.Facts), as it was when it was
-- requested, so an approval later follows the same rules. NULL on requests from
-- before it was kept.
ALTER TABLE request_system_records ADD COLUMN title_facts jsonb;
ALTER TABLE request_system_actions ADD COLUMN title_facts jsonb;

-- +goose Down
ALTER TABLE request_system_actions DROP COLUMN title_facts;
ALTER TABLE request_system_records DROP COLUMN title_facts;
DROP TABLE request_system_rules;
