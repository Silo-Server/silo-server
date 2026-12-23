-- +goose Up
-- A v1 public key cannot become a v2 signing commitment. Retain the old
-- rows for enrollment history and end only the sessions they authorized.
ALTER TABLE public.auth_person_keys DROP CONSTRAINT auth_person_keys_public_key_check;
ALTER TABLE public.auth_device_keys DROP CONSTRAINT auth_device_keys_public_key_check;

UPDATE public.auth_person_keys SET revoked_at = now()
WHERE octet_length(public_key) = 65 AND revoked_at IS NULL;
UPDATE public.auth_device_keys SET revoked_at = now()
WHERE octet_length(public_key) = 65 AND revoked_at IS NULL;
UPDATE public.auth_sessions s SET revoked_at = now()
FROM public.auth_device_keys d
WHERE s.device_key_id = d.id AND octet_length(d.public_key) = 65 AND s.revoked_at IS NULL;

ALTER TABLE public.auth_person_keys ADD CONSTRAINT auth_person_keys_public_key_check
    CHECK (octet_length(public_key) = 32 OR (octet_length(public_key) = 65 AND revoked_at IS NOT NULL));
ALTER TABLE public.auth_device_keys ADD CONSTRAINT auth_device_keys_public_key_check
    CHECK (octet_length(public_key) = 32 OR (octet_length(public_key) = 65 AND revoked_at IS NOT NULL));

-- +goose Down
-- Restoring the old constraints fails atomically if v2 keys exist.
-- Reverting the schema never reactivates a key or a session.
ALTER TABLE public.auth_person_keys DROP CONSTRAINT auth_person_keys_public_key_check,
    ADD CONSTRAINT auth_person_keys_public_key_check CHECK (octet_length(public_key) = 65);
ALTER TABLE public.auth_device_keys DROP CONSTRAINT auth_device_keys_public_key_check,
    ADD CONSTRAINT auth_device_keys_public_key_check CHECK (octet_length(public_key) = 65);
