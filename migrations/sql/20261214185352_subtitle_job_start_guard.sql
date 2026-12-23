-- +goose Up
-- Workers from before the upgrade can still start a canceled job.
ALTER TABLE subtitle_ai_jobs ADD COLUMN start_guarded boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE subtitle_ai_jobs DROP COLUMN start_guarded;
