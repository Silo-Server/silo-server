-- +goose Up
ALTER TABLE media_request_targets
    ADD COLUMN retry_after timestamptz,
    ADD COLUMN previous_attempts jsonb NOT NULL DEFAULT '[]';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_routes WHERE actions <> '[]') OR
    EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE media_request_targets DROP COLUMN retry_after, DROP COLUMN previous_attempts;
