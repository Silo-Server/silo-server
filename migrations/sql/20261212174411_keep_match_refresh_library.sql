-- +goose Up
-- Ordinary work has no match scope. A request ID prevents work started
-- before a split from settling the new request, even in the same library.
ALTER TABLE metadata_refresh_debt
    ADD COLUMN match_folder_id integer,
    ADD COLUMN match_request_id uuid;

-- +goose Down
ALTER TABLE metadata_refresh_debt
    DROP COLUMN match_request_id,
    DROP COLUMN match_folder_id;
