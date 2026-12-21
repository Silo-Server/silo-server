-- +goose Up
ALTER TABLE request_settings ADD COLUMN version_policy jsonb NOT NULL DEFAULT '{}';
ALTER TABLE request_group_limits ADD COLUMN version_policy jsonb NOT NULL DEFAULT '{}';
ALTER TABLE request_user_limits ADD COLUMN version_policy jsonb NOT NULL DEFAULT '{}';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_settings WHERE version_policy <> '{}') OR
    EXISTS (SELECT 1 FROM request_group_limits WHERE version_policy <> '{}') OR
    EXISTS (SELECT 1 FROM request_user_limits WHERE version_policy <> '{}') OR
    EXISTS (SELECT 1 FROM media_requests WHERE requester_choices ? 'intent') OR
    EXISTS (SELECT 1 FROM request_routes WHERE actions @> '[{"explicit_only":true}]') THEN
   RAISE EXCEPTION 'A version-aware server is required for saved policies, routes or requests';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE request_user_limits DROP COLUMN version_policy;
ALTER TABLE request_group_limits DROP COLUMN version_policy;
ALTER TABLE request_settings DROP COLUMN version_policy;
