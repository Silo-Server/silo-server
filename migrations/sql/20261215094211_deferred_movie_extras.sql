-- +goose Up
ALTER TABLE movie_match_queue ADD COLUMN deferred_extra_paths text[];

-- +goose Down
ALTER TABLE movie_match_queue DROP COLUMN deferred_extra_paths;
