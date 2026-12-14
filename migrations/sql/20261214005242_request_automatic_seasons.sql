-- +goose Up
-- Older rows cannot distinguish an explicit selection from inferred seasons.
-- Conservatively keep those exact across the upgrade.
ALTER TABLE media_requests ADD COLUMN automatic_seasons boolean NOT NULL DEFAULT false;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_routes WHERE actions <> '[]') OR
    EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE media_requests DROP COLUMN automatic_seasons;
