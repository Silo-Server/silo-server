-- +goose Up
-- Keep the stored PIN and its revision. Existing owner changes must be
-- reconciled by the account before its next profile set can replace them.
UPDATE public.profile_set_edits
SET by = 'account', actor_user_id = NULL, replaced_owner = false,
    settled_at = NULL, revision = DEFAULT
WHERE field = 'pin' AND by = 'owner';

ALTER TABLE public.profile_set_edits
    ADD CONSTRAINT profile_set_edits_shared_pin CHECK (field <> 'pin' OR by <> 'owner');

-- +goose Down
-- A pending PIN change may already have been reconciled by the account.
ALTER TABLE public.profile_set_edits DROP CONSTRAINT profile_set_edits_shared_pin;
