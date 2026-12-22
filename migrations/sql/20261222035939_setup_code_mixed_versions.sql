-- +goose NO TRANSACTION

-- +goose Up
-- Setup codes beside servers that predate them (docs/architecture/app-keys.md,
-- "Setup codes during a rolling upgrade"). What is stored makes an older
-- server refuse a setup code, leave its approvals alone and keep its record,
-- whenever it runs beside this one:
--
-- * A setup code is its own kind, setup. An older server's redeem switches on
--   the kind and refuses one it doesn't know without spending it, so it can
--   never enroll app keys with a setup code. purpose, which marked a setup
--   code as a session code until now, goes: the kind says it.
-- * A used setup or session code keeps its row until its status and undo
--   end: the redeem moves expires_at to then, and every reader takes a row
--   as redeemable only while redeemed_at is null. An older server's hourly
--   cleanup deletes by expires_at alone, so it now keeps the row too.
-- * setup_approved_at marks a device sign-in approved by a session a setup
--   code opened or let in. Such a request keeps status pending, which an
--   older server answers as still waiting, so only a server that records the
--   tie collects it.
-- * setup_code_limited marks a session a setup code's session let in,
--   directly or through others, so it keeps that session's limits after the
--   approving session's row is gone (no reference constraint follows it).
-- * An older server ending such a session doesn't end what is tied to it;
--   a repair on servers of this release does, judged by when it ended.
--
-- Online while other replicas serve sign-ins (DEVELOPMENT.md, "Keep
-- migrations online"): each statement commits on its own, the new columns are
-- nullable or take a constant default, the checks are added NOT VALID and
-- validated in statements of their own, and every statement is safe to run
-- again.
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_kind_check;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_kind_check
    CHECK (kind IN ('join', 'session', 'sign_in_link', 'setup')) NOT VALID;
ALTER TABLE public.auth_app_codes VALIDATE CONSTRAINT auth_app_codes_kind_check;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_purpose_check;
-- +goose StatementBegin
DO '
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_schema = ''public'' AND table_name = ''auth_app_codes'' AND column_name = ''purpose'') THEN
        UPDATE public.auth_app_codes SET kind = ''setup'' WHERE purpose = ''setup'';
    END IF;
END
';
-- +goose StatementEnd
ALTER TABLE public.auth_app_codes DROP COLUMN IF EXISTS purpose;
UPDATE public.auth_app_codes SET expires_at = redeemed_at + interval '1 hour'
    WHERE kind IN ('session', 'setup') AND redeemed_at IS NOT NULL AND expires_at < redeemed_at + interval '1 hour';

ALTER TABLE public.device_login_requests ADD COLUMN IF NOT EXISTS setup_approved_at timestamptz;
ALTER TABLE public.auth_sessions ADD COLUMN IF NOT EXISTS setup_code_limited boolean NOT NULL DEFAULT false;
-- +goose StatementBegin
DO '
BEGIN
    WITH RECURSIVE tree AS (
        SELECT id FROM public.auth_sessions WHERE opened_via = ''setup_code''
        UNION
        SELECT s.id FROM public.auth_sessions s JOIN tree t ON s.approved_by_session_id = t.id
    )
    UPDATE public.auth_sessions SET setup_code_limited = true
    WHERE id IN (SELECT id FROM tree) AND opened_via IS DISTINCT FROM ''setup_code'' AND NOT setup_code_limited;
END
';
-- +goose StatementEnd
-- The repair (auth.Service.RepairSetupCodeTies) looks for such sessions that
-- ended recently; this keeps its look to those few rows.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_setup_ended;
CREATE INDEX CONCURRENTLY idx_auth_sessions_setup_ended ON public.auth_sessions (revoked_at)
    WHERE revoked_at IS NOT NULL AND (opened_via = 'setup_code' OR setup_code_limited);

-- +goose Down
-- The build before this one reads a setup code as a session code with
-- purpose setup and doesn't know the approval mark or the session mark.
-- Unspent setup codes are deleted, so none can be redeemed as an ordinary
-- session code; spent ones go back to that form for their status and undo.
-- A setup approval no device collected is denied, as that build would
-- collect it without its tie.
ALTER TABLE public.auth_app_codes ADD COLUMN IF NOT EXISTS purpose text;
DELETE FROM public.auth_app_codes WHERE kind = 'setup' AND redeemed_at IS NULL;
UPDATE public.auth_app_codes SET kind = 'session', purpose = 'setup' WHERE kind = 'setup';
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_kind_check;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_kind_check
    CHECK (kind IN ('join', 'session', 'sign_in_link')) NOT VALID;
ALTER TABLE public.auth_app_codes VALIDATE CONSTRAINT auth_app_codes_kind_check;
ALTER TABLE public.auth_app_codes DROP CONSTRAINT IF EXISTS auth_app_codes_purpose_check;
ALTER TABLE public.auth_app_codes ADD CONSTRAINT auth_app_codes_purpose_check
    CHECK (purpose IS NULL OR (purpose = 'setup' AND kind = 'session')) NOT VALID;
ALTER TABLE public.auth_app_codes VALIDATE CONSTRAINT auth_app_codes_purpose_check;
UPDATE public.device_login_requests SET status = 'denied', denied_at = NOW(), updated_at = NOW()
    WHERE setup_approved_at IS NOT NULL AND status = 'pending';
ALTER TABLE public.device_login_requests DROP COLUMN IF EXISTS setup_approved_at;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_auth_sessions_setup_ended;
ALTER TABLE public.auth_sessions DROP COLUMN IF EXISTS setup_code_limited;
