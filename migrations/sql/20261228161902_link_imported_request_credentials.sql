-- +goose Up
-- Remember the exact imported entry even after deletion. Reusing the same
-- configuration key must never reconnect a borrower to a new credential.
ALTER TABLE request_integrations ADD COLUMN imported_config_id bigint;

-- +goose Down
-- An import retired the old key. Older servers cannot resolve its replacement.
UPDATE request_integrations SET enabled = false WHERE imported_config_id IS NOT NULL;
ALTER TABLE request_integrations DROP COLUMN imported_config_id;
