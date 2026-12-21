-- +goose Up
-- Existing servers permit no per-request overrides until an administrator
-- explicitly enables individual fields.
ALTER TABLE request_integrations ADD COLUMN request_options jsonb NOT NULL DEFAULT '{}';
ALTER TABLE media_requests ADD COLUMN requester_choices jsonb NOT NULL DEFAULT '{}';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_integrations WHERE request_options <> '{}') OR
    EXISTS (SELECT 1 FROM media_requests WHERE requester_choices <> '{}') THEN
   RAISE EXCEPTION 'A choice-aware server is required for saved request options';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE media_requests DROP COLUMN requester_choices;
ALTER TABLE request_integrations DROP COLUMN request_options;
