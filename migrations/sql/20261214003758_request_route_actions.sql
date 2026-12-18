-- +goose Up
ALTER TABLE request_routes ADD COLUMN actions jsonb NOT NULL DEFAULT '[]'
    CHECK (jsonb_typeof(actions) = 'array' AND jsonb_array_length(actions) <= 64);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_routes WHERE actions <> '[]') OR
    EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE request_routes DROP COLUMN actions;
