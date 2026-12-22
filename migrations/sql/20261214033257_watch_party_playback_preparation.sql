-- +goose Up
-- A pending attempt owns its stream slot and can serve bytes, but it has
-- not started viewing. NULL is ordinary playback, including after activation.
ALTER TABLE playback_v3_attempts
    ADD COLUMN party_preparation_revision BIGINT;

CREATE UNIQUE INDEX playback_v3_pending_party_member
    ON playback_v3_attempts ((normalized_request #>> '{watch_party_preparation,room_id}'), user_id, profile_id)
    WHERE party_preparation_revision IS NOT NULL AND stopped_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS playback_v3_pending_party_member;
ALTER TABLE playback_v3_attempts DROP COLUMN IF EXISTS party_preparation_revision;
