-- +goose NO TRANSACTION

-- +goose Up
-- Signing in with a setup code (docs/architecture/app-keys.md, "Signing in
-- with a setup code"): a Silo app with no app keys trades a setup code for an
-- ordinary login session. auth_sessions.opened_via accepts 'setup_code' for
-- that session. It may do less than a device sign-in's session
-- (auth.SessionOrigin.Allows): it never mints access that outlives it.
-- Its via_device_sign_in is false, which the check tying the two columns
-- together already accepts, so that check is unchanged.
-- auth_app_codes.redeemed_session_id names the session, so the issuing
-- session's status read can say which device used the code and "Not you?
-- Remove it" can end it. No reference constraint: ending or deleting a
-- session never writes this table, and the retention step deletes the row
-- past expires_at as before.
--
-- Online while other replicas serve sign-ins (DEVELOPMENT.md, "Keep
-- migrations online"): each statement commits on its own. The new column is
-- nullable, so adding it rewrites no row. The check is replaced NOT VALID,
-- which takes the table's lock only for the swap, then validated in a
-- statement of its own under a lock that lets sign-ins and refreshes go on.
-- Every statement is safe to run again.
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_session_id text;

ALTER TABLE public.auth_sessions
    DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
    ADD CONSTRAINT auth_sessions_opened_via_check
        CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo', 'setup_code')) NOT VALID;
ALTER TABLE public.auth_sessions VALIDATE CONSTRAINT auth_sessions_opened_via_check;

-- +goose Down
-- An older build does not know 'setup_code'. Read as no recorded origin it
-- would keep what that build keeps for sessions older than the record
-- (approving a device sign-in, creating an API key, linking a sign-in
-- provider account), which is lasting access "Not you? Remove it" could no
-- longer take back. So the rollback ends every such session: it is revoked,
-- and its opened_via is cleared so the narrower check can be restored. The
-- app signs in again. A row already revoked keeps its time.
-- +goose StatementBegin
DO '
BEGIN
    LOCK TABLE public.auth_sessions IN ACCESS EXCLUSIVE MODE;
    UPDATE public.auth_sessions
    SET revoked_at = COALESCE(revoked_at, NOW()), opened_via = NULL
    WHERE opened_via = ''setup_code'';
    ALTER TABLE public.auth_sessions
        DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
        ADD CONSTRAINT auth_sessions_opened_via_check
            CHECK (opened_via IN (''password'', ''provider'', ''device_login'', ''app_key'', ''impersonation'', ''demo''));
END
';
-- +goose StatementEnd
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_session_id;
