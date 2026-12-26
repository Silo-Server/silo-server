-- +goose Up
-- What a refresh does with a channel a source lists for the first time:
-- 'off' adds it turned off, as before; 'on' adds it turned on; 'groups' adds
-- it turned on when its group is one of followed_groups, and off otherwise.
-- Following a group also turns on the channels it has. tv_sources holds a
-- few rows, so the checks are quick.
ALTER TABLE public.tv_sources
    ADD COLUMN IF NOT EXISTS new_channels text NOT NULL DEFAULT 'off',
    ADD COLUMN IF NOT EXISTS followed_groups text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT tv_sources_new_channels_check CHECK (new_channels IN ('off', 'on', 'groups')),
    ADD CONSTRAINT tv_sources_followed_groups_check CHECK (cardinality(followed_groups) <= 500);

-- +goose Down
ALTER TABLE public.tv_sources
    DROP CONSTRAINT IF EXISTS tv_sources_followed_groups_check,
    DROP CONSTRAINT IF EXISTS tv_sources_new_channels_check,
    DROP COLUMN IF EXISTS followed_groups,
    DROP COLUMN IF EXISTS new_channels;
