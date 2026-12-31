-- +goose Up
-- Walk the succeeded-job retention index without rewriting jobs that still
-- identify the source of a stored image.
CREATE TABLE metadata_image_cache_retention_cursor (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    after_completed_at timestamptz NOT NULL DEFAULT '-infinity',
    after_id bigint NOT NULL DEFAULT 0,
    cycle_started_at timestamptz NOT NULL DEFAULT '-infinity'
);

INSERT INTO metadata_image_cache_retention_cursor DEFAULT VALUES;

-- +goose Down
DROP TABLE metadata_image_cache_retention_cursor;
