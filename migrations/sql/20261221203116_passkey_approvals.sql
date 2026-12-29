-- +goose Up
-- The binding belongs to this exact person key. The map holds only
-- per-account tags and public commitments. A retired tag maps to "".
ALTER TABLE public.auth_person_keys
    ADD COLUMN passkey_approvals jsonb NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(passkey_approvals) = 'object');

-- +goose Down
ALTER TABLE public.auth_person_keys DROP COLUMN passkey_approvals;
