-- +goose Up
-- Links on a home network or VPN address now wait until an administrator
-- confirms that address. A server that already has a public URL keeps making
-- links on it; the server ignores this row unless the address is private.
INSERT INTO server_settings (key, value)
SELECT 'server.public_url_private_kept', value
FROM server_settings
WHERE key = 'server.public_url'
  AND btrim(value) <> ''
ON CONFLICT (key) DO NOTHING;

-- +goose Down
DELETE FROM server_settings
WHERE key IN ('server.public_url_private_kept', 'server.public_url_private_confirmed');
