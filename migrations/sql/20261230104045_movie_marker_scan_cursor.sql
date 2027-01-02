-- +goose Up
-- Shared position of the scheduled movie scan. The file can disappear
-- between runs, so keep its order keys without a foreign key.
CREATE TABLE movie_marker_scan_cursor (
    singleton boolean PRIMARY KEY CHECK (singleton),
    retried boolean NOT NULL,
    file_created_at timestamptz NOT NULL,
    file_id bigint NOT NULL
);

-- +goose Down
DROP TABLE movie_marker_scan_cursor;
