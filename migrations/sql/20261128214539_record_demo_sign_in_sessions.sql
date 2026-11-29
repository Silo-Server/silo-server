-- +goose NO TRANSACTION

-- +goose Up
-- A login session opened by demo sign-in records how it was opened:
-- auth_sessions.opened_via accepts 'demo'. Such a session may use the server
-- and approve a device sign-in that is waiting now, and nothing that leaves
-- lasting access to the account behind ("Demo sessions" in
-- docs/architecture/app-keys.md). Its via_device_sign_in is false, which the
-- check tying the two columns together already accepts, so that check is
-- unchanged.
--
-- A device sign-in approved from such a session is collected as one too:
-- device_login_requests.approved_by_demo_session records that the approval
-- came from one. It is false for every other approval, and for every request
-- already stored.
--
-- No statement changes a stored row. A column with a constant default is
-- added without rewriting the table. The check is replaced NOT VALID, which
-- holds auth_sessions' exclusive lock only for the swap and reads no row, and
-- then validated in a statement of its own: that one reads every stored
-- session under a lock that lets sign-ins and refreshes go on.
--
-- The migration runs outside a transaction so that it holds one table's lock
-- at a time: a server of the previous release takes the two tables in either
-- order (approving a device reads the session first, collecting one writes
-- the request first), so holding both at once could deadlock with it. Each
-- statement can run again, which is how goose retries a migration that
-- failed part way.
ALTER TABLE public.device_login_requests
    ADD COLUMN IF NOT EXISTS approved_by_demo_session boolean NOT NULL DEFAULT FALSE;

ALTER TABLE public.auth_sessions
    DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
    ADD CONSTRAINT auth_sessions_opened_via_check
        CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo')) NOT VALID;
ALTER TABLE public.auth_sessions VALIDATE CONSTRAINT auth_sessions_opened_via_check;

-- +goose Down
-- An older build does not know 'demo'. Read as no recorded origin, the least
-- trusted kind it knows, such a session would still be allowed what that
-- build keeps for sessions older than the record (approving a device sign-in
-- that then opens an ordinary session, creating an API key, linking a sign-in
-- provider account), which is lasting access a demo visitor must not get. So
-- the rollback ends every demo session instead: it is revoked, and its
-- opened_via is cleared so the narrower check can be restored. A visitor of a
-- public demo signs in again with one click. A row already revoked keeps its
-- time.
--
-- A device sign-in a demo session approved and the device has not collected
-- yet would be collected by an older build as an ordinary device sign-in, so
-- it is withdrawn (denied, as revoking the approving account's sessions
-- withdraws its approvals) before the column goes.
--
-- Each table is locked first, with the lock its ALTER needs, so a demo
-- session or approval written while the rollback runs cannot slip past the
-- update and no lock is upgraded part way. Each table is changed in a
-- transaction of its own, for the reason the Up gives. One lock reaches past
-- its table: revoking a session fires auth_sessions_withdraw_preapprovals,
-- which takes ROW EXCLUSIVE on device_login_requests while auth_sessions is
-- held exclusively. That cannot deadlock: ROW EXCLUSIVE conflicts with
-- nothing a server holds on device_login_requests, so the rollback never
-- waits for it, and a demo session never approves a sign-in in advance, so
-- the trigger finds no row to change.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public' AND table_name = 'device_login_requests'
          AND column_name = 'approved_by_demo_session'
    ) THEN
        LOCK TABLE public.device_login_requests IN ACCESS EXCLUSIVE MODE;
        UPDATE public.device_login_requests
        SET status = 'denied', denied_at = COALESCE(denied_at, NOW()), updated_at = NOW()
        WHERE approved_by_demo_session AND status = 'approved';
        ALTER TABLE public.device_login_requests DROP COLUMN approved_by_demo_session;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
    LOCK TABLE public.auth_sessions IN ACCESS EXCLUSIVE MODE;
    UPDATE public.auth_sessions
    SET revoked_at = COALESCE(revoked_at, NOW()), opened_via = NULL
    WHERE opened_via = 'demo';
    ALTER TABLE public.auth_sessions
        DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
        ADD CONSTRAINT auth_sessions_opened_via_check
            CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation'));
END
$$;
-- +goose StatementEnd
