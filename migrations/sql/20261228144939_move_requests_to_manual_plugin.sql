-- +goose Up
-- No old server can enqueue another request between the copy and the drop.
LOCK TABLE media_requests, media_request_events, media_request_follows, media_request_targets IN ACCESS EXCLUSIVE MODE;

-- Never hand an installed plugin's records to the bundled manual provider.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM plugin_installations WHERE plugin_id = 'silo.requests.manual')
       OR EXISTS (SELECT FROM request_system_settings WHERE plugin_id = 'silo.requests.manual')
       OR EXISTS (SELECT FROM request_system_records WHERE plugin_id = 'silo.requests.manual') THEN
        RAISE EXCEPTION 'Plugin ID silo.requests.manual is already in use';
    END IF;
END $$;
-- +goose StatementEnd

-- The base request and approval permissions are implicit in every system.
INSERT INTO request_permission_systems (plugin_id, capability_id, media_types, permissions)
VALUES ('silo.requests.manual', 'requests', '{movie,series}', '[]');

-- Keep explicit choices and revisions. Revision 1 still means nobody chose.
UPDATE request_system_settings
SET plugin_id = 'silo.requests.manual', capability_id = 'requests',
    share_requester_email = false, media_types = '{movie,series}', ready = true,
    problem = '', described_at = now()
WHERE plugin_id IS NULL;
ALTER TABLE request_system_settings
    DROP CONSTRAINT request_system_settings_active_check,
    ALTER COLUMN plugin_id SET NOT NULL,
    ALTER COLUMN plugin_id SET DEFAULT 'silo.requests.manual',
    ALTER COLUMN capability_id SET NOT NULL,
    ALTER COLUMN capability_id SET DEFAULT 'requests',
    ALTER COLUMN media_types SET DEFAULT '{movie,series}',
    ALTER COLUMN ready SET DEFAULT true;

-- Keep numeric IDs as text so existing links still resolve. The manual
-- plugin watches for arrivals without repeating an order that may already
-- have reached a service. Only an old request with no profile at all belongs
-- to the account's primary profile. Never reassign a deleted profile's data.
WITH original AS (
    SELECT m.*, p.id AS profile,
        m.media_type || ':tmdb:' || m.tmdb_id AS title_key,
        CASE WHEN m.tvdb_id > 0 THEN m.tvdb_id::text END AS tvdb,
        CASE WHEN octet_length(btrim(m.imdb_id)) <= 256 THEN nullif(btrim(m.imdb_id), '') END AS imdb,
        CASE WHEN m.outcome <> 'active' THEN 'ended'
             WHEN m.status = 'completed' THEN 'done'
             WHEN m.status = 'pending' THEN 'waiting'
             WHEN m.status = 'approved' AND (m.submit_lease_until IS NULL OR m.submit_lease_until <= now())
                  AND NOT EXISTS (SELECT FROM media_request_targets t WHERE t.request_id = m.id AND t.status <> 'failed')
                 THEN 'waiting'
             ELSE 'working' END AS phase
    FROM media_requests m
    JOIN user_profiles p ON p.user_id = m.requested_by_user_id
        AND CASE WHEN m.requested_by_profile_id = '' THEN p.is_primary ELSE p.id = m.requested_by_profile_id END
)
INSERT INTO request_system_records (
    id, plugin_id, capability_id, user_id, profile_id, app_key_id, poster_path,
    media_type, external_ids, title_keys, name, year, seasons, title_facts,
    permissions, approval, approved_permissions, phase, started_at,
    label, detail, reason, content, unique_keys, due_at, data, created_at, updated_at)
SELECT id, 'silo.requests.manual', 'requests', requested_by_user_id, profile, granted_app_key_id, poster_path,
    media_type, jsonb_strip_nulls(jsonb_build_object('tmdb', tmdb_id::text, 'imdb', imdb, 'tvdb', tvdb)),
    array_remove(ARRAY[media_type || ':imdb:' || imdb, title_key, media_type || ':tvdb:' || tvdb], NULL),
    title, coalesce(year, 0), seasons, nullif(routing_facts, '{}'::jsonb),
    '{request}', CASE WHEN outcome = 'declined' THEN 'declined'
                      WHEN phase = 'waiting' AND status = 'pending' THEN 'pending'
                      WHEN status = 'pending' THEN 'not_needed'
                      ELSE 'granted' END,
    CASE WHEN status = 'pending' OR outcome = 'declined' THEN '{}'::text[] ELSE '{request}' END,
    phase, CASE WHEN phase IN ('working', 'done') THEN coalesce(approved_at, created_at) END,
    CASE outcome WHEN 'cancelled' THEN 'Cancelled' WHEN 'failed' THEN 'Request failed' ELSE '' END,
    '', outcome_reason,
    CASE
        WHEN phase = 'waiting' AND status = 'pending' THEN '{"actions":[{"id":"approve","kind":"REQUEST_ACTION_KIND_APPROVE","style":"primary"},
                                           {"id":"decline","kind":"REQUEST_ACTION_KIND_DECLINE","style":"danger","needsInput":true},
                                           {"id":"cancel","kind":"REQUEST_ACTION_KIND_CANCEL","style":"danger","confirmText":"Cancel this request?"}]}'::jsonb
        WHEN phase IN ('waiting', 'working') THEN '{"actions":[{"id":"cancel","kind":"REQUEST_ACTION_KIND_CANCEL","style":"danger","confirmText":"Cancel this request?"}]}'::jsonb
        ELSE '{}'::jsonb END,
    -- Only watches that have not been submitted are still withdrawable.
    CASE WHEN phase = 'waiting' AND source = 'watchlist' THEN ARRAY[title_key, 'watchlist:' || title_key]
         ELSE ARRAY[title_key] END, CASE WHEN phase IN ('waiting', 'working') THEN now() END,
    ''::bytea, created_at, updated_at
FROM original;

INSERT INTO request_system_keys (plugin_id, capability_id, unique_key, record_id)
SELECT plugin_id, capability_id, unnest(unique_keys), id
FROM request_system_records
WHERE plugin_id = 'silo.requests.manual' AND phase IN ('waiting', 'working');

-- Match the old quota, including withdrawn requests. A deleted profile's
-- usage still counts against the account until the original window expires.
INSERT INTO request_system_usage (record_id, permission, plugin_id, capability_id, user_id, profile_id, media_type, used_at, withdrawn)
SELECT m.id, 'request', 'silo.requests.manual', 'requests', m.requested_by_user_id, r.profile_id,
       m.media_type, m.created_at, m.outcome = 'cancelled'
FROM media_requests m
LEFT JOIN request_system_records r ON r.id = m.id AND r.plugin_id = 'silo.requests.manual'
WHERE m.outcome = 'active' OR (m.outcome = 'cancelled' AND m.last_error = '');

-- History only, never sent to a plugin. Keep earlier order IDs, diagnostics
-- and events out of the public record. Preserve deletion of a user's data
-- and the original deletion policies for followers and event actors.
CREATE TABLE request_system_archive (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id text NOT NULL,
    record_id text REFERENCES request_system_records(id) ON DELETE CASCADE,
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind text NOT NULL,
    details jsonb NOT NULL,
    actor_user_id integer REFERENCES users(id) ON DELETE SET NULL,
    follower_user_id integer,
    follower_profile_id text,
    FOREIGN KEY (follower_user_id, follower_profile_id) REFERENCES user_profiles(user_id, id) ON DELETE CASCADE
);
INSERT INTO request_system_archive (request_id, record_id, user_id, kind, details, actor_user_id, follower_user_id, follower_profile_id)
SELECT m.id, r.id, m.requested_by_user_id, h.*
FROM media_requests m
LEFT JOIN request_system_records r ON r.id = m.id AND r.plugin_id = 'silo.requests.manual'
CROSS JOIN LATERAL (
    SELECT 'request', to_jsonb(m), NULL::integer, NULL::integer, NULL::text
    UNION ALL
    SELECT 'target', to_jsonb(t), NULL, NULL, NULL FROM media_request_targets t WHERE t.request_id = m.id
    UNION ALL
    SELECT 'event', to_jsonb(e) - 'actor_user_id', e.actor_user_id, NULL, NULL FROM media_request_events e WHERE e.request_id = m.id
    UNION ALL
    SELECT 'follow', to_jsonb(f) - 'user_id' - 'profile_id', NULL, f.user_id, f.profile_id FROM media_request_follows f WHERE f.request_id = m.id
) h;
CREATE INDEX request_system_archive_record_idx ON request_system_archive (record_id);
CREATE INDEX request_system_archive_user_idx ON request_system_archive (user_id);
CREATE INDEX request_system_archive_actor_idx ON request_system_archive (actor_user_id) WHERE actor_user_id IS NOT NULL;
CREATE INDEX request_system_archive_follower_idx ON request_system_archive (follower_user_id, follower_profile_id) WHERE follower_user_id IS NOT NULL;

DROP TABLE media_request_follows, media_request_events, media_request_targets, media_requests;

-- +goose Down
-- Reinstating the previous queue could submit an order twice.
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'Restore the pre-upgrade backup to return to the previous request system';
END $$;
-- +goose StatementEnd
