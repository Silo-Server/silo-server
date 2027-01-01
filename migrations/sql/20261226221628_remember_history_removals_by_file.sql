-- +goose Up
-- A play may still be running when its title is removed from History.
-- The requested file ID follows the play across catalog changes, even
-- when a split leaves the title's cutoff behind. Like the session log,
-- these cutoffs survive the file leaving the catalog.
CREATE TABLE user_history_removed_files (
    user_id bigint NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    media_file_id bigint NOT NULL,
    removed_before timestamptz NOT NULL,
    PRIMARY KEY (user_id, profile_id, media_file_id)
);

-- +goose Down
DROP TABLE user_history_removed_files;
