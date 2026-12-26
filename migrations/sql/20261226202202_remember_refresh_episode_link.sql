-- +goose Up
-- The scan and the final metadata rebuild can run on different workers.
-- Keep the episode the refresh cleared alongside its job ID until a retry
-- can compare it with the episode the scan found.
ALTER TABLE media_files ADD COLUMN refresh_unlink_episode_id text;

-- +goose Down
ALTER TABLE media_files DROP COLUMN refresh_unlink_episode_id;
