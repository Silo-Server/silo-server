-- +goose Up
-- The delivery (request_system_turns.deliver_claim) that last handed this
-- event, or the one it replaced, to the plugin. While that turn is in force the
-- plugin may be acting on it, and someone who takes it back has to wait.
ALTER TABLE request_system_events ADD COLUMN handed_claim text;

-- +goose Down
ALTER TABLE request_system_events DROP COLUMN handed_claim;
