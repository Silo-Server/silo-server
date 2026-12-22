-- +goose Up
-- The request may be purged before the session ends. Retain only its verified
-- fingerprint so a phone can end this pairing without matching a device name.
ALTER TABLE auth_sessions ADD COLUMN verified_login_binding TEXT
    CHECK (verified_login_binding ~ '^[A-Za-z0-9_-]{43}$');

UPDATE auth_sessions s SET verified_login_binding = r.binding_hash
FROM device_login_requests r
WHERE r.auth_session_id = s.id AND r.status = 'consumed'
    AND r.binding_checked AND r.binding_hash IS NOT NULL
    AND r.approved_by_user_id = s.user_id;

-- +goose Down
ALTER TABLE auth_sessions DROP COLUMN verified_login_binding;
