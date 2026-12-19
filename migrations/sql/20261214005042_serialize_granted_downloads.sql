-- +goose Up
-- +goose StatementBegin
-- Take the users FK lock before the key, as account changes do. Keep
-- the key locked through the write so revocation sees the committed rows.
CREATE FUNCTION public.lock_download_app_key(account_id integer, installation text)
RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
    IF installation NOT LIKE 'silo-app-%' THEN
        RETURN true;
    END IF;
    PERFORM 1 FROM public.users WHERE id = account_id FOR KEY SHARE;
    PERFORM 1 FROM public.auth_device_keys
        WHERE id = substring(installation FROM 10)::uuid AND user_id = account_id
          AND enrolled_via = 'grant' AND status = 'active' AND revoked_at IS NULL
        FOR SHARE;
    RETURN FOUND;
END
$$;

CREATE OR REPLACE FUNCTION public.check_download_app_key() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF public.lock_download_app_key(NEW.user_id, NEW.device_id) THEN
            RETURN NEW;
        END IF;
    ELSE
        -- PostgreSQL has locked the monitor by this point. Writers take
        -- the key first, including upserts through their INSERT trigger.
        -- A writer from an older server must never wait here on a revoker
        -- that may already be waiting for this monitor.
        PERFORM 1 FROM public.auth_device_keys
            WHERE id = substring(NEW.device_id FROM 10)::uuid AND user_id = NEW.user_id
              AND enrolled_via = 'grant' AND status = 'active' AND revoked_at IS NULL
            FOR SHARE NOWAIT;
        IF FOUND THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'Download installation is no longer active' USING ERRCODE = '23514';
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.check_download_app_key() RETURNS trigger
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

DROP FUNCTION public.lock_download_app_key(integer, text);
-- +goose StatementEnd
