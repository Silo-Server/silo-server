-- +goose Up
-- Each key names the installation and capability that supplied the episode
-- IDs. Local NFO uses installation 0. These are matches, not catalog keys.
ALTER TABLE episodes ADD COLUMN custom_provider_ids jsonb;

-- +goose Down
ALTER TABLE episodes DROP COLUMN custom_provider_ids;
