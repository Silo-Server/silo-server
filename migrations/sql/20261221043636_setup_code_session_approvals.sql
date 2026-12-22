-- +goose NO TRANSACTION

-- +goose Up
-- A session a setup code opened may approve a TV sign-in and a playback
-- handoff for its own account (docs/architecture/app-keys.md, "Signing in
-- with a setup code"), and "Not you? Remove it" must end what it let in.
-- approved_by_session_id records the login session that approved a device
-- sign-in: on the request when it is approved, and on the session the device
-- collects. The undo follows it from the setup code's session to every
-- session it let in, and on from those.
--
-- No reference constraint, as for auth_app_codes.redeemed_session_id: ending
-- or deleting a session never writes these rows, and a request or session
-- naming one that is gone has nothing left to end.
--
-- Online while other replicas serve sign-ins (DEVELOPMENT.md, "Keep
-- migrations online"): the columns are nullable, so adding them rewrites no
-- row, and the indexes are built concurrently, each after dropping any copy
-- an interrupted run left (an interrupted concurrent build leaves an invalid
-- index that IF NOT EXISTS would keep). Every statement is safe to run again.
ALTER TABLE public.device_login_requests ADD COLUMN IF NOT EXISTS approved_by_session_id text;
ALTER TABLE public.auth_sessions ADD COLUMN IF NOT EXISTS approved_by_session_id text;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_approved_by_session_id;
CREATE INDEX CONCURRENTLY idx_auth_sessions_approved_by_session_id
    ON public.auth_sessions (approved_by_session_id) WHERE approved_by_session_id IS NOT NULL;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_device_login_requests_approved_by_session_id;
CREATE INDEX CONCURRENTLY idx_device_login_requests_approved_by_session_id
    ON public.device_login_requests (approved_by_session_id) WHERE approved_by_session_id IS NOT NULL;

-- +goose Down
-- An older build refuses these approvals and can't trace them, so "Not you?
-- Remove it" could no longer end a TV a setup code's session let in. The
-- rollback ends them first: every live session descended from a setup code's
-- session, and every approval such a session made that no device collected.
-- It revokes in SQL, so nothing is announced: their streams run until their
-- leases end.
-- +goose StatementBegin
DO '
BEGIN
    WITH RECURSIVE tree AS (
        SELECT id FROM public.auth_sessions WHERE opened_via = ''setup_code''
        UNION
        SELECT s.id FROM public.auth_sessions s JOIN tree t ON s.approved_by_session_id = t.id
    )
    UPDATE public.auth_sessions SET revoked_at = COALESCE(revoked_at, NOW())
    WHERE id IN (SELECT id FROM tree) AND opened_via IS DISTINCT FROM ''setup_code'';
    WITH RECURSIVE tree AS (
        SELECT id FROM public.auth_sessions WHERE opened_via = ''setup_code''
        UNION
        SELECT s.id FROM public.auth_sessions s JOIN tree t ON s.approved_by_session_id = t.id
    )
    UPDATE public.device_login_requests SET status = ''denied'', denied_at = NOW(), updated_at = NOW()
    WHERE approved_by_session_id IN (SELECT id FROM tree) AND status = ''approved'';
END
';
-- +goose StatementEnd
DROP INDEX CONCURRENTLY IF EXISTS public.idx_device_login_requests_approved_by_session_id;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_approved_by_session_id;
ALTER TABLE public.auth_sessions DROP COLUMN IF EXISTS approved_by_session_id;
ALTER TABLE public.device_login_requests DROP COLUMN IF EXISTS approved_by_session_id;
