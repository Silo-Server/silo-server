-- +goose Up
-- Keep totals on the same row as the last committed key. A server that
-- already finished has no row and does not start another pass.
ALTER TABLE marker_packing_cursor
    ADD COLUMN requires_space_check boolean NOT NULL DEFAULT false,
    ADD COLUMN rows_scanned bigint NOT NULL DEFAULT 0,
    ADD COLUMN rows_packed bigint NOT NULL DEFAULT 0,
    ADD COLUMN payload_bytes_saved bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE marker_packing_cursor
    DROP COLUMN payload_bytes_saved,
    DROP COLUMN rows_packed,
    DROP COLUMN rows_scanned,
    DROP COLUMN requires_space_check;
