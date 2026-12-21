-- +goose Up
ALTER TABLE request_integrations ADD COLUMN profile_policies jsonb NOT NULL DEFAULT '{}';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM request_integrations WHERE profile_policies <> '{}') OR
    EXISTS (SELECT 1 FROM request_routes WHERE jsonb_path_exists(actions, '$[*].profile_policy')) THEN
   RAISE EXCEPTION 'Clear server and routing profile restrictions before downgrading';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE request_integrations DROP COLUMN profile_policies;
