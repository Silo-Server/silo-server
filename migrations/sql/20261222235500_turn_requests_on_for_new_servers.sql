-- +goose Up
-- A new server takes requests from the start: each waits for an administrator,
-- who gets the title. A server with an account keeps what it has, because a
-- stored false does not say whether someone chose it.
UPDATE request_settings SET requests_enabled = true
WHERE id AND NOT EXISTS (SELECT FROM users);

-- +goose Down
-- The setting is the administrator's from here on.
SELECT 1;
