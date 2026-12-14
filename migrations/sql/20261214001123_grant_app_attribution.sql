-- +goose Up
-- +goose StatementBegin
-- Before this migration a redeemer could override the signed name with
-- device_name. Keep those names out of approved app attribution.
ALTER TABLE public.auth_device_keys
    ADD COLUMN grant_name_approved boolean NOT NULL DEFAULT false;

-- Historical attribution belongs to the request and survives key retirement.
ALTER TABLE public.media_requests
    ADD COLUMN granted_app_key_id text NOT NULL DEFAULT '',
    ADD COLUMN granted_app_name text NOT NULL DEFAULT '';

-- The server derives silo-app-<key UUID> from the live session. Serialize
-- new registrations with revocation, including registrations from a monitor
-- or worker which began before the key was revoked.
CREATE FUNCTION public.check_download_app_key() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM public.auth_device_keys
        WHERE id = substring(NEW.device_id FROM 10)::uuid AND user_id = NEW.user_id
          AND enrolled_via = 'grant' AND status = 'active' AND revoked_at IS NULL
        FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Download installation is no longer active' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER downloads_check_app_key
    BEFORE INSERT ON public.downloads FOR EACH ROW
    WHEN (NEW.device_id LIKE 'silo-app-%')
    EXECUTE FUNCTION public.check_download_app_key();

CREATE TRIGGER subscriptions_check_app_key
    BEFORE INSERT OR UPDATE OF active ON public.download_subscriptions FOR EACH ROW
    WHEN (NEW.active AND NEW.device_id LIKE 'silo-app-%')
    EXECUTE FUNCTION public.check_download_app_key();

-- Every key revocation path, including a provider unlink or account change,
-- withdraws the managed entries and pauses monitoring in the same transaction.
CREATE FUNCTION public.revoke_app_downloads() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    installation text := 'silo-app-' || NEW.id::text;
BEGIN
    UPDATE public.downloads
        SET status = 'revoked', revoked_at = NEW.revoked_at,
            revoked_reason = 'app_key_revoked', updated_at = now()
        WHERE user_id = NEW.user_id AND device_id = installation AND status <> 'revoked';
    UPDATE public.download_subscriptions
        SET active = false, updated_at = now()
        WHERE user_id = NEW.user_id AND device_id = installation AND active;
    RETURN NEW;
END
$$;

CREATE TRIGGER device_keys_revoke_downloads
    AFTER UPDATE OF revoked_at ON public.auth_device_keys FOR EACH ROW
    WHEN (NEW.enrolled_via = 'grant' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL)
    EXECUTE FUNCTION public.revoke_app_downloads();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS device_keys_revoke_downloads ON public.auth_device_keys;
DROP FUNCTION IF EXISTS public.revoke_app_downloads();
DROP TRIGGER IF EXISTS subscriptions_check_app_key ON public.download_subscriptions;
DROP TRIGGER IF EXISTS downloads_check_app_key ON public.downloads;
DROP FUNCTION IF EXISTS public.check_download_app_key();
ALTER TABLE public.media_requests DROP COLUMN IF EXISTS granted_app_key_id,
    DROP COLUMN IF EXISTS granted_app_name;
ALTER TABLE public.auth_device_keys DROP COLUMN IF EXISTS grant_name_approved;
-- +goose StatementEnd
