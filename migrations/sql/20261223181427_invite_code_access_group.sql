-- +goose Up
-- The access group an account created with the signup code joins; NULL is the
-- server's default group. RESTRICT: losing the group would silently send the
-- code's next signups to the default group, which may allow more.
ALTER TABLE invite_codes
    ADD COLUMN access_group_id BIGINT REFERENCES access_groups(id) ON DELETE RESTRICT;

CREATE INDEX idx_invite_codes_access_group ON invite_codes (access_group_id)
    WHERE access_group_id IS NOT NULL;

-- +goose Down
-- Without the column a code creates accounts in the default group, which may
-- allow more than the group it named. Disable those codes first.
UPDATE invite_codes SET enabled = false WHERE access_group_id IS NOT NULL;
DROP INDEX IF EXISTS idx_invite_codes_access_group;
ALTER TABLE invite_codes DROP COLUMN IF EXISTS access_group_id;
