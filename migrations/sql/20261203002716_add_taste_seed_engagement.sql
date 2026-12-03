-- +goose Up
-- +goose StatementBegin
-- Server engagement behind the taste-seed picker: for each title watched in
-- the last 180 days, how many profiles watched it, with episodes counted
-- toward their series, and the title's place in the picker's order among
-- them. The refresh_taste_seed_engagement task rewrites it on a schedule,
-- once across the cluster, so every API server ranks the picker the same
-- way without counting every profile's viewing per request. Only titles with
-- at least one watcher have a row; the picker ranks the rest as unwatched.
-- content_id is a soft reference, so silo_rename_content_ids moves a row
-- with its title, and a deleted title's row stays until the next refresh,
-- unread because the picker joins media_items.
CREATE TABLE public.taste_seed_engagement (
    content_id text    PRIMARY KEY,
    watchers   integer NOT NULL CHECK (watchers > 0),
    -- 1 for the title the picker offers first, and so on: by watchers, then
    -- catalog rank, year and content ID as of the refresh. Not unique, so a
    -- refresh can shift ranks in one statement.
    rank       bigint  NOT NULL
);
CREATE INDEX idx_taste_seed_engagement_rank ON public.taste_seed_engagement (rank);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.taste_seed_engagement;
-- +goose StatementEnd
