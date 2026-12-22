-- +goose NO TRANSACTION

-- +goose Up
-- Setup codes (docs/architecture/app-keys.md, "Setup codes", "Signing in with
-- a setup code"):
--
-- * auth_app_codes: a setup code is its own kind, setup, so a server that
--   predates it refuses one at redeem without spending it. The issuing
--   session follows a session or setup code by handle (never by the code):
--   redeemed_device_key_id and redeemed_person_key_id name the keys an
--   Open in Silo redeem enrolled (redeemed_person_key_created when it made the
--   person key), redeemed_session_id the session a setup code was traded for,
--   and undone_at the first "Not you? Remove it". No reference constraints:
--   revoking or deleting a key or session never writes this table, and the
--   retention step deletes the row past expires_at.
-- * auth_sessions.opened_via accepts setup_code. approved_by_session_id
--   records the login session that approved the device sign-in or handoff
--   that opened a session, and device_login_requests.approved_by_session_id
--   the one that approved a request: "Not you? Remove it" and ending the
--   phone follow them to what it let in. setup_code_limited marks a session
--   a setup code's session let in, directly or through others, so it keeps
--   that session's limits after the approving session's row is deleted. No
--   reference constraints either: a row naming a session that is gone has
--   nothing left to end.
--
-- Online while other replicas serve sign-ins (DEVELOPMENT.md, "Keep
-- migrations online"): each statement commits on its own, the new columns
-- are nullable or take a constant default, so adding them rewrites no row,
-- the checks are replaced NOT VALID and validated in statements of their
-- own, and the indexes are built CONCURRENTLY, each after dropping any copy
-- an interrupted run left.
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS handle uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_device_key_id uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_person_key_id uuid;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_person_key_created boolean NOT NULL DEFAULT false;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS undone_at timestamptz;
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS redeemed_session_id text;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_kind_check;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_kind_check
    CHECK (kind IN ('join', 'session', 'sign_in_link', 'setup')) NOT VALID;
ALTER TABLE public.auth_app_codes VALIDATE CONSTRAINT auth_app_codes_kind_check;
DROP INDEX CONCURRENTLY IF EXISTS public.auth_app_codes_handle_idx;
CREATE UNIQUE INDEX CONCURRENTLY auth_app_codes_handle_idx ON public.auth_app_codes (handle) WHERE handle IS NOT NULL;

ALTER TABLE public.auth_sessions
    DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
    ADD CONSTRAINT auth_sessions_opened_via_check
        CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo', 'setup_code')) NOT VALID;
ALTER TABLE public.auth_sessions VALIDATE CONSTRAINT auth_sessions_opened_via_check;
ALTER TABLE public.auth_sessions ADD COLUMN IF NOT EXISTS approved_by_session_id text;
ALTER TABLE public.auth_sessions ADD COLUMN IF NOT EXISTS setup_code_limited boolean NOT NULL DEFAULT false;
ALTER TABLE public.device_login_requests ADD COLUMN IF NOT EXISTS approved_by_session_id text;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_approved_by_session_id;
CREATE INDEX CONCURRENTLY idx_auth_sessions_approved_by_session_id
    ON public.auth_sessions (approved_by_session_id) WHERE approved_by_session_id IS NOT NULL;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_device_login_requests_approved_by_session_id;
CREATE INDEX CONCURRENTLY idx_device_login_requests_approved_by_session_id
    ON public.device_login_requests (approved_by_session_id) WHERE approved_by_session_id IS NOT NULL;

-- +goose Down
-- A build from before setup codes knows neither the setup kind nor the
-- setup_code origin, and can't trace or limit what a setup code's session let
-- in. Before any column goes, one atomic step ends all of it: every
-- setup_code session, every session it let in (setup_code_limited, which
-- also finds a TV whose phone's row is already deleted) and on from those,
-- and every approval among them that no device collected; it deletes every
-- setup code. It revokes in SQL, so nothing is announced: their streams run
-- until their leases end. The step reads only columns it finds, so it can run
-- again after an interruption, before or after the drops that follow.
-- +goose StatementBegin
DO '
DECLARE
    has_tie boolean := EXISTS (SELECT 1 FROM information_schema.columns
        WHERE table_schema = ''public'' AND table_name = ''auth_sessions'' AND column_name = ''approved_by_session_id'');
    has_limit boolean := EXISTS (SELECT 1 FROM information_schema.columns
        WHERE table_schema = ''public'' AND table_name = ''auth_sessions'' AND column_name = ''setup_code_limited'');
    has_request_tie boolean := EXISTS (SELECT 1 FROM information_schema.columns
        WHERE table_schema = ''public'' AND table_name = ''device_login_requests'' AND column_name = ''approved_by_session_id'');
    ended text[];
BEGIN
    LOCK TABLE public.auth_sessions IN SHARE ROW EXCLUSIVE MODE;
    IF has_tie AND has_limit THEN
        EXECUTE ''WITH RECURSIVE tree AS (
                SELECT id FROM public.auth_sessions WHERE opened_via = ''''setup_code'''' OR setup_code_limited
                UNION
                SELECT s.id FROM public.auth_sessions s JOIN tree t ON s.approved_by_session_id = t.id
            ) SELECT COALESCE(array_agg(id), ''''{}'''') FROM tree'' INTO ended;
    ELSIF has_limit THEN
        EXECUTE ''SELECT COALESCE(array_agg(id), ''''{}'''') FROM public.auth_sessions
            WHERE opened_via = ''''setup_code'''' OR setup_code_limited'' INTO ended;
    ELSE
        SELECT COALESCE(array_agg(id), ''{}'') INTO ended FROM public.auth_sessions WHERE opened_via = ''setup_code'';
    END IF;
    UPDATE public.auth_sessions SET revoked_at = COALESCE(revoked_at, NOW()) WHERE id = ANY(ended);
    UPDATE public.auth_sessions SET opened_via = NULL WHERE opened_via = ''setup_code'';
    IF has_request_tie THEN
        EXECUTE ''UPDATE public.device_login_requests SET status = ''''denied'''', denied_at = NOW(), updated_at = NOW()
            WHERE approved_by_session_id = ANY($1) AND status = ''''approved'''''' USING ended;
    END IF;
    DELETE FROM public.auth_app_codes WHERE kind = ''setup'';
    ALTER TABLE public.auth_sessions
        DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
        ADD CONSTRAINT auth_sessions_opened_via_check
            CHECK (opened_via IN (''password'', ''provider'', ''device_login'', ''app_key'', ''impersonation'', ''demo''));
    ALTER TABLE public.auth_app_codes
        DROP CONSTRAINT IF EXISTS auth_app_codes_kind_check,
        ADD CONSTRAINT auth_app_codes_kind_check CHECK (kind IN (''join'', ''session'', ''sign_in_link''));
END
';
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS public.idx_device_login_requests_approved_by_session_id;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_approved_by_session_id;
DROP INDEX CONCURRENTLY IF EXISTS public.auth_app_codes_handle_idx;
ALTER TABLE public.device_login_requests DROP COLUMN IF EXISTS approved_by_session_id;
ALTER TABLE public.auth_sessions DROP COLUMN IF EXISTS setup_code_limited;
ALTER TABLE public.auth_sessions DROP COLUMN IF EXISTS approved_by_session_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_session_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS undone_at;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_person_key_created;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_person_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS redeemed_device_key_id;
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS handle;
