-- +goose Up
-- +goose StatementBegin
-- Setup codes (docs/architecture/app-keys.md, "Setup codes"): a session app
-- code issued for the Set up a phone or tablet panel. The issuing session
-- reads the code's state by handle (never by the code), so the panel can
-- say "Alex's iPhone is set up". purpose records why the code was issued;
-- a setup code may travel in a setup link a verified Silo app receives.
-- redeemed_device_key_id names the device key the redeem enrolled, and
-- redeemed_person_key_id the person key it enrolled when the account had
-- none, so "Not you? Remove it" can undo both. No reference constraints:
-- revoking or deleting a key never writes this table, and the retention step
-- deletes the row past expires_at as before.
ALTER TABLE public.auth_app_codes ADD COLUMN handle uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN purpose text;
ALTER TABLE public.auth_app_codes ADD COLUMN redeemed_device_key_id uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN redeemed_person_key_id uuid;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_purpose_check
    CHECK (purpose IS NULL OR (purpose = 'setup' AND kind = 'session'));
CREATE UNIQUE INDEX auth_app_codes_handle_idx ON public.auth_app_codes (handle) WHERE handle IS NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS public.auth_app_codes_handle_idx;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_purpose_check;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_person_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_device_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS purpose;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS handle;
-- +goose StatementEnd
