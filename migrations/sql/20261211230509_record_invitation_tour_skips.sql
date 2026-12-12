-- +goose Up
-- The invitation can be deleted before the account creates its first profile.
-- Pin the decision to the tour that was current when the account was invited.
ALTER TABLE users ADD COLUMN invitation_skipped_tour text;

UPDATE users u SET invitation_skipped_tour = 'core-2026-07'
FROM invitations i
WHERE i.accepted_user_id = u.id AND i.accepted_at IS NOT NULL AND NOT i.show_tour;

-- +goose Down
ALTER TABLE users DROP COLUMN invitation_skipped_tour;
