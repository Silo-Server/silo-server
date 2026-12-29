-- +goose Up
-- The first schema seeds playback.ffmpeg_path with the install path of the
-- FFmpeg package the server image used to ship. The image now ships its own
-- build at another path, so on every database that never changed the setting
-- the stored row names a missing binary and shows as a value an administrator
-- set. Clear rows still holding that seed: blank means discovery, which finds
-- the shipped build and still finds the older package on a host that only has
-- that. An administrator who typed the same path gets discovery too, which
-- differs only on a host with both builds installed. Any other value stays.
UPDATE server_settings
SET value = ''
WHERE key = 'playback.ffmpeg_path'
  AND value = '/usr/lib/jellyfin-ffmpeg/ffmpeg';

-- +goose Down
-- Intentionally a no-op: a cleared seed cannot be told apart from a blank an
-- administrator saved.
SELECT 1;
