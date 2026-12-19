-- +goose NO TRANSACTION

-- +goose Up
-- Setup codes (docs/architecture/app-keys.md, "Setup codes"): a session app
-- code issued for the Set up a phone or tablet panel. The issuing session
-- reads the code's state by handle (never by the code), so the panel can
-- say "Alex's iPhone is set up". purpose records why the code was issued;
-- a setup code may travel in a setup link a verified Silo app receives.
-- redeemed_device_key_id names the device key the redeem enrolled, and
-- redeemed_person_key_id the person key that device enrolled under: one the
-- redeem made (redeemed_person_key_created) when the account had none, or
-- the account's own. "Not you? Remove it" revokes what the redeem made and
-- reports whether the account's live person key is still that one;
-- undone_at marks the first undo, so a key enrolled after it is not taken
-- for a replacement. No reference constraints:
-- revoking or deleting a key never writes this table, and the retention step
-- deletes the row past expires_at as before.
--
-- Online while other replicas serve app codes (DEVELOPMENT.md, "Keep
-- migrations online"): each statement commits on its own. The new columns
-- are nullable or take a constant default, so adding them rewrites no row. The
-- check is added NOT VALID, which takes the table's lock only for the swap,
-- then validated in a statement of its own under a lock that lets app code
-- requests go on. The handle index is built CONCURRENTLY after dropping any
-- copy an interrupted run left. Every statement is safe to run again.
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS handle uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS purpose text;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_device_key_id uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_person_key_id uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_person_key_created boolean NOT NULL DEFAULT false;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS undone_at timestamptz;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_purpose_check;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_purpose_check
    CHECK (purpose IS NULL OR (purpose = 'setup' AND kind = 'session')) NOT VALID;
ALTER TABLE public.auth_app_codes VALIDATE CONSTRAINT auth_app_codes_purpose_check;
DROP INDEX CONCURRENTLY IF EXISTS public.auth_app_codes_handle_idx;
CREATE UNIQUE INDEX CONCURRENTLY auth_app_codes_handle_idx ON public.auth_app_codes (handle) WHERE handle IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.auth_app_codes_handle_idx;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_purpose_check;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS undone_at;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_person_key_created;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_person_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_device_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS purpose;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS handle;
