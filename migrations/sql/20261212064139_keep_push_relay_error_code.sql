-- +goose Up
-- A refusal can explain a failed replay while the original delivery
-- remains unknown. Keep its code separate from the attempt's outcome.
ALTER TABLE push_delivery_attempts ADD COLUMN relay_error_code varchar(256);

-- +goose Down
ALTER TABLE push_delivery_attempts DROP COLUMN relay_error_code;
