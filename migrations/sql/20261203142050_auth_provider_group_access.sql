-- +goose Up
-- Provider groups drive access groups (docs/architecture/external-sign-in.md,
-- "Access groups from provider groups").
--
-- plugin_auth_group_mappings holds one sign-in provider's switch, apart from
-- plugin_auth_bindings so a binding write or a provisioning pass, which
-- replaces the whole binding row, can't reset it. state 'releasing' means the
-- mapping is being turned off and its accounts are moving to the fallback
-- group; nothing assigns a tier from it meanwhile. source is the provider's
-- group-namespace fingerprint the rules were written for.
CREATE TABLE plugin_auth_group_mappings (
    plugin_installation_id   BIGINT PRIMARY KEY REFERENCES plugin_installations(id) ON DELETE CASCADE,
    state                    TEXT NOT NULL DEFAULT 'off' CHECK (state IN ('off', 'on', 'releasing')),
    revision                 BIGINT NOT NULL DEFAULT 1,
    fallback_access_group_id BIGINT NOT NULL REFERENCES access_groups(id) ON DELETE RESTRICT,
    source                   TEXT NOT NULL DEFAULT '',
    created_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Ordered rules: the first rule whose provider group the person is in picks
-- the access group. provider_group_id is the plugin's canonical group id,
-- compared byte for byte.
CREATE TABLE plugin_auth_group_rules (
    id                     BIGSERIAL PRIMARY KEY,
    plugin_installation_id BIGINT NOT NULL REFERENCES plugin_auth_group_mappings(plugin_installation_id) ON DELETE CASCADE,
    position               INTEGER NOT NULL CHECK (position >= 0),
    provider_group_id      TEXT NOT NULL CHECK (provider_group_id <> ''),
    provider_group_name    TEXT NOT NULL DEFAULT '',
    access_group_id        BIGINT NOT NULL REFERENCES access_groups(id) ON DELETE RESTRICT,
    UNIQUE (plugin_installation_id, position),
    UNIQUE (plugin_installation_id, provider_group_id)
);

CREATE INDEX idx_plugin_auth_group_rules_access_group ON plugin_auth_group_rules (access_group_id);
CREATE INDEX idx_plugin_auth_group_mappings_fallback ON plugin_auth_group_mappings (fallback_access_group_id);

-- The latest complete membership a provider reported for the identity, with
-- the answer sequence value it was recorded under, so an older answer never
-- overwrites a newer one. NULL until a plugin reports one.
ALTER TABLE plugin_auth_identities
    ADD COLUMN group_membership         JSONB,
    ADD COLUMN group_membership_source  TEXT NOT NULL DEFAULT '',
    ADD COLUMN group_membership_seen_at TIMESTAMPTZ,
    ADD COLUMN group_membership_seq     BIGINT NOT NULL DEFAULT 0;

-- access_group_pinned: an administrator owns the account's access group, so
-- provider rules leave it alone. Every existing account starts pinned; an
-- account a sign-in provider creates starts unpinned.
-- access_group_assignment_pending: a rule's group change failed and is retried
-- by the scheduled pass.
ALTER TABLE users
    ADD COLUMN access_group_pinned             BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN access_group_assignment_pending BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
-- Before the tables that track them go, move every account the rules manage
-- (an unpinned user account linked to an installation whose mapping is on or
-- releasing) to that mapping's fallback group, so a downgrade leaves no
-- provider-granted access group that nothing tracks any longer.
UPDATE users u
SET access_group_id = released.fallback_access_group_id,
    access_policy_revision = u.access_policy_revision + 1,
    updated_at = NOW()
FROM (
    SELECT DISTINCT ON (i.user_id) i.user_id, m.fallback_access_group_id
    FROM plugin_auth_identities i
    JOIN plugin_auth_group_mappings m ON m.plugin_installation_id = i.plugin_installation_id
    WHERE m.state IN ('on', 'releasing')
    ORDER BY i.user_id, m.plugin_installation_id
) released
WHERE u.id = released.user_id
    AND u.role = 'user'
    AND NOT u.access_group_pinned
    AND u.access_group_id IS DISTINCT FROM released.fallback_access_group_id;
ALTER TABLE users
    DROP COLUMN IF EXISTS access_group_assignment_pending,
    DROP COLUMN IF EXISTS access_group_pinned;
ALTER TABLE plugin_auth_identities
    DROP COLUMN IF EXISTS group_membership_seq,
    DROP COLUMN IF EXISTS group_membership_seen_at,
    DROP COLUMN IF EXISTS group_membership_source,
    DROP COLUMN IF EXISTS group_membership;
DROP TABLE IF EXISTS plugin_auth_group_rules;
DROP TABLE IF EXISTS plugin_auth_group_mappings;
