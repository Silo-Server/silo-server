-- +goose NO TRANSACTION

-- +goose Up
-- Every Audiobookshelf-compatible token records the login session its sign-in
-- opened, and is live only while that session is. No foreign key: a token
-- whose session row is gone is not live.
--
-- The migration runs outside a transaction so the column's exclusive lock on
-- abs_sessions is not held through the backfill: a server of the previous
-- release locks users, then auth_sessions, then abs_sessions. Both statements
-- can run again, which is how goose retries a migration that failed part way.
ALTER TABLE public.abs_sessions ADD COLUMN IF NOT EXISTS auth_session_id text;

-- Sign-ins made before the link stay signed in. Each one that can still
-- refresh gets a login session of its own, so it is listed and can be ended.
-- A sign-in is a family_id, or for tokens older than that column the rows
-- stored together, which share created_at (releases before 0.24 stored the
-- access token apart; such a token stays unlinked and runs out within its
-- hour). One that already has a link, on a second run, is left alone.
--
-- The block is one transaction and takes its locks in the servers' order.
-- Holding the accounts first also keeps sign-ins, refreshes and sign-outs
-- everywhere of those accounts out until it commits. An app ending one of its
-- own sign-ins locks only token rows, so it could still deadlock with this;
-- Postgres then aborts one of them, and the migration can run again.
-- +goose StatementBegin
DO $$
BEGIN
    PERFORM 1 FROM public.users u
    WHERE EXISTS (SELECT 1 FROM public.abs_sessions a WHERE a.user_id = u.id AND a.revoked_at IS NULL)
       OR EXISTS (SELECT 1 FROM public.auth_sessions s
                  WHERE s.user_id = u.id AND s.device_name = 'abs-compat' AND s.revoked_at IS NULL)
    ORDER BY u.id
    FOR NO KEY UPDATE;

    CREATE TEMPORARY TABLE abs_sign_in_links ON COMMIT DROP AS
    SELECT user_id, profile_id, family_id, stored_at, gen_random_uuid()::text AS auth_session_id,
           signed_in_at, expires_at
    FROM (
        SELECT user_id, profile_id, family_id,
               CASE WHEN family_id IS NULL THEN created_at END AS stored_at,
               MIN(created_at) AS signed_in_at,
               -- At least a refresh token's default lifetime: a server of the
               -- previous release renews tokens without extending the session.
               GREATEST(MAX(expires_at), now() + interval '30 days') AS expires_at
        FROM public.abs_sessions
        GROUP BY 1, 2, 3, 4
        HAVING bool_and(auth_session_id IS NULL)
           AND bool_or(token_type = 'refresh' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now()))
    ) sign_ins;

    -- The login sessions those sign-ins opened were never tied to them, so
    -- ending one ended nothing. Nobody holds their tokens; the new sessions
    -- replace them. Audiobookshelf sign-in stored no address and no device
    -- beyond this name, which any other app reporting the name does have.
    PERFORM 1 FROM public.auth_sessions s
    WHERE s.device_name = 'abs-compat' AND s.ip_address IS NULL AND s.device_id IS NULL
      AND s.device_platform IS NULL AND s.device_key_id IS NULL AND s.impersonator_user_id IS NULL
      AND s.revoked_at IS NULL
    ORDER BY s.id
    FOR UPDATE;

    UPDATE public.auth_sessions s SET revoked_at = now()
    WHERE s.device_name = 'abs-compat' AND s.ip_address IS NULL AND s.device_id IS NULL
      AND s.device_platform IS NULL AND s.device_key_id IS NULL AND s.impersonator_user_id IS NULL
      AND s.revoked_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM public.abs_sessions a WHERE a.user_id = s.user_id AND a.auth_session_id = s.id);

    INSERT INTO public.auth_sessions (id, user_id, device_name, created_at, expires_at, opened_via, via_device_sign_in)
    SELECT auth_session_id, user_id, 'abs-compat', signed_in_at, expires_at, 'password', FALSE
    FROM abs_sign_in_links;

    -- Only the tokens still in use: a family keeps every token it ever had,
    -- and the servers find the session of any other through its family.
    UPDATE public.abs_sessions a SET auth_session_id = l.auth_session_id
    FROM abs_sign_in_links l
    WHERE a.user_id = l.user_id AND a.profile_id = l.profile_id AND a.family_id = l.family_id
      AND a.revoked_at IS NULL AND (a.expires_at IS NULL OR a.expires_at > now());

    -- These get a family too, named after the session: a playback session
    -- records its sign-in's family, and without one it would play on after the
    -- login session ends.
    UPDATE public.abs_sessions a SET auth_session_id = l.auth_session_id, family_id = l.auth_session_id
    FROM abs_sign_in_links l
    WHERE a.user_id = l.user_id AND a.profile_id = l.profile_id
      AND a.family_id IS NULL AND l.family_id IS NULL AND a.created_at = l.stored_at;
END
$$;
-- +goose StatementEnd

-- +goose Down
ALTER TABLE public.abs_sessions DROP COLUMN IF EXISTS auth_session_id;
