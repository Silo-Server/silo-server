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
-- A server of the previous release collects a request without reading that
-- column, so it would open an ordinary device_login session from a demo
-- approval. Only this release sets demo_collection_checked when it collects,
-- and device_login_requests_demo_collection_check refuses to store a
-- collected demo approval without it: the older server's collection fails
-- (it answers 500), the session it inserted in the same transaction rolls back
-- with it, and the request stays approved. Silo's own sign-in screens treat
-- the 500 as temporary and poll again until a server of this release collects
-- it. Two give up on the 500, and the visitor starts again: Jellyfin Quick
-- Connect clients, whose status poll already read the request as approved
-- and which exchange it once, and the Android TV remote-playback handoff,
-- which does not retry a failed poll.
--
-- Sessions demo sign-in opened before this release record no origin, so the
-- last statement marks them: every live session with no recorded origin, or
-- opened by a device sign-in, on the account demo.username names becomes a
-- demo session ("Marking the demo account's sessions" below). No other
-- stored row changes. A column with a constant default is added without
-- rewriting the table. Each check is added
-- NOT VALID, which holds its table's exclusive lock only for the swap and
-- reads no row, and then validated in a statement of its own: that one reads
-- every stored row under a lock that lets sign-ins, refreshes and device
-- sign-ins go on.
--
-- The migration runs outside a transaction so that it holds one table's lock
-- at a time: a server of the previous release takes the two tables in either
-- order (approving a device reads the session first, collecting one writes
-- the request first), so holding both at once could deadlock with it. Each
-- statement can run again, which is how goose retries a migration that
-- failed part way.
ALTER TABLE public.device_login_requests
    ADD COLUMN IF NOT EXISTS approved_by_demo_session boolean NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS demo_collection_checked boolean NOT NULL DEFAULT FALSE,
    DROP CONSTRAINT IF EXISTS device_login_requests_demo_collection_check,
    ADD CONSTRAINT device_login_requests_demo_collection_check
        CHECK (NOT approved_by_demo_session OR status <> 'consumed' OR demo_collection_checked) NOT VALID;
ALTER TABLE public.device_login_requests VALIDATE CONSTRAINT device_login_requests_demo_collection_check;

ALTER TABLE public.auth_sessions
    DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
    ADD CONSTRAINT auth_sessions_opened_via_check
        CHECK (opened_via IN ('password', 'provider', 'device_login', 'app_key', 'impersonation', 'demo')) NOT VALID;
ALTER TABLE public.auth_sessions VALIDATE CONSTRAINT auth_sessions_opened_via_check;

-- Marking the demo account's sessions. A session with no recorded origin
-- keeps what sessions older than the record keep, issuing credentials
-- included, so once demo mode is turned off a visitor's session from before
-- this release could still create an API key or link a provider. A device
-- sign-in a visitor approved before this release was collected as an
-- ordinary device_login session, which may issue credentials too. A session
-- on the demo account cannot be told apart from a visitor's, so every live
-- one with no recorded origin or opened by a device sign-in is marked. A
-- marked session can no longer issue credentials; whoever holds a password
-- for the account signs in again to get a password session that can.
--
-- The account is found as demo sign-in finds it: demo.username, a plain
-- (never encrypted) setting, trimmed of the white space Go's
-- strings.TrimSpace trims, matched case-insensitively against the username.
-- An unset, empty or blank setting, or one naming no account, marks nothing.
-- Neither demo mode nor the account's role or enabled state is read: a demo
-- that has been turned off is the case this guards, and so is a visitor's
-- session on an account promoted later on a database whose promotion did not
-- end sessions; an administrator demo.username names signs in again. Revoked
-- sessions are left alone; an expired one is marked like a live one, which
-- changes nothing a server does with it. A session an administrator opened
-- to act as the account is not a visitor's and is left as it is.
--
-- A session a device sign-in opened carries via_device_sign_in true: every
-- device_login session (the reconciling migration gave that origin to every
-- device sign-in the previous release flagged before it ran), and a session
-- with no recorded origin that a server of the previous release collected
-- after it ran. Marked, its flag becomes false, the value this release stores
-- for a demo session a device collected, so the check tying the two columns
-- together holds. Every marked session is limited to itself in the
-- account's session list, as every demo session is, collected by a device
-- or not.
--
-- The statement locks only the rows it changes, in auth_sessions, and reads
-- users and server_settings without locking them. Like any two statements
-- that end or change several of an account's sessions, it can deadlock with
-- a bulk revoke of the demo account's sessions running at the same moment if
-- the two lock the rows in opposite orders; Postgres aborts one of them, and
-- an aborted migration runs again from the top at the next start. Sessions
-- a server of the previous release opens after it runs keep no origin;
-- auth.ReadSessionOrigin reads a session with no recorded origin on the
-- account demo.username names, matched by the same rule, as a demo session.
UPDATE public.auth_sessions AS s
SET opened_via = 'demo',
    via_device_sign_in = CASE WHEN s.via_device_sign_in THEN FALSE ELSE s.via_device_sign_in END
FROM (
    SELECT btrim(value, U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000') AS username
    FROM public.server_settings
    WHERE key = 'demo.username'
) AS d
JOIN public.users AS u ON u.username = d.username::citext
WHERE d.username <> ''
  AND s.user_id = u.id
  AND (s.opened_via IS NULL OR s.opened_via = 'device_login')
  AND s.revoked_at IS NULL
  AND s.impersonator_user_id IS NULL;

-- +goose Down
-- An older build does not know 'demo'. Read as no recorded origin, the least
-- trusted kind it knows, such a session would still be allowed what that
-- build keeps for sessions older than the record (approving a device sign-in
-- that then opens an ordinary session, creating an API key, linking a sign-in
-- provider account), which is lasting access a demo visitor must not get. So
-- the rollback ends every demo session instead: it is revoked, and its
-- opened_via is cleared so the narrower check can be restored. That covers
-- the sessions the Up marked as demo sessions too. A visitor of a public demo
-- signs in again with one click. A row already revoked keeps its time.
--
-- A device sign-in a demo session approved and the device has not collected
-- yet would be collected by an older build as an ordinary device sign-in, so
-- it is withdrawn (denied, as revoking the approving account's sessions
-- withdraws its approvals) before the column goes. The check on collecting
-- such an approval, which names that column, goes before it, with the column
-- only this release sets when it collects.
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
--
-- The blocks are quoted with single quotes, not dollar quotes, because the
-- Up reads server_settings and the migration check refuses a dollar-quoted
-- body in a migration that names that table.
-- +goose StatementBegin
DO '
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = ''public'' AND table_name = ''device_login_requests''
          AND column_name = ''approved_by_demo_session''
    ) THEN
        LOCK TABLE public.device_login_requests IN ACCESS EXCLUSIVE MODE;
        ALTER TABLE public.device_login_requests
            DROP CONSTRAINT IF EXISTS device_login_requests_demo_collection_check,
            DROP COLUMN IF EXISTS demo_collection_checked;
        UPDATE public.device_login_requests
        SET status = ''denied'', denied_at = COALESCE(denied_at, NOW()), updated_at = NOW()
        WHERE approved_by_demo_session AND status = ''approved'';
        ALTER TABLE public.device_login_requests DROP COLUMN approved_by_demo_session;
    END IF;
END
';
-- +goose StatementEnd

-- +goose StatementBegin
DO '
BEGIN
    LOCK TABLE public.auth_sessions IN ACCESS EXCLUSIVE MODE;
    UPDATE public.auth_sessions
    SET revoked_at = COALESCE(revoked_at, NOW()), opened_via = NULL
    WHERE opened_via = ''demo'';
    ALTER TABLE public.auth_sessions
        DROP CONSTRAINT IF EXISTS auth_sessions_opened_via_check,
        ADD CONSTRAINT auth_sessions_opened_via_check
            CHECK (opened_via IN (''password'', ''provider'', ''device_login'', ''app_key'', ''impersonation''));
END
';
-- +goose StatementEnd
