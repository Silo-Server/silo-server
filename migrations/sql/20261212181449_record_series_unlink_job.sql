-- +goose Up
-- A worker can stop after clearing a series but before scanning it again.
-- Only the job that cleared these files can resume that scan.
ALTER TABLE media_files ADD COLUMN refresh_unlink_job_id text;

-- +goose Down
ALTER TABLE media_files DROP COLUMN refresh_unlink_job_id;
