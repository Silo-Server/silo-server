-- +goose Up
ALTER TABLE request_system_library ADD COLUMN episode_metadata_incomplete boolean;
ALTER TABLE request_system_actions ADD COLUMN origin text NOT NULL DEFAULT '';

-- A hard delete removes the plugin record and its data. Watchlist sync still
-- needs to know that this profile has already asked for the title.
CREATE TABLE request_system_deleted_titles (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    title_key text NOT NULL,
    PRIMARY KEY (user_id, profile_id, title_key),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles(user_id, id) ON DELETE CASCADE
);

-- The archive preserves these facts even for orders that were sent before
-- the upgrade and can no longer be withdrawn by removing a watchlist item.
UPDATE request_system_records r
SET content = r.content || jsonb_build_object(
    'origin', coalesce(a.details->>'source', 'direct'),
    'failed', a.details->>'outcome' = 'failed')
FROM request_system_archive a
WHERE a.record_id = r.id AND a.kind = 'request';

-- Pre-release Manual records used an extra unique key to mark watchlist adds.
UPDATE request_system_records
SET content = content || '{"origin":"watchlist"}'::jsonb,
    unique_keys = array_remove(unique_keys, 'watchlist:' || media_type || ':tmdb:' || (external_ids->>'tmdb'))
WHERE plugin_id = 'silo.requests.manual'
  AND ('watchlist:' || media_type || ':tmdb:' || (external_ids->>'tmdb')) = ANY(unique_keys);
DELETE FROM request_system_keys WHERE plugin_id = 'silo.requests.manual' AND unique_key LIKE 'watchlist:%';

-- +goose Down
-- Dropping deletion history would allow a sync to resubmit withdrawn titles.
-- +goose StatementBegin
DO $$
BEGIN
    RAISE EXCEPTION 'Restore a pre-upgrade backup to revert request history';
END $$;
-- +goose StatementEnd
