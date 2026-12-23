-- +goose NO TRANSACTION

-- +goose Up
-- A device sign-in records whether the session that approved it is one that
-- may manage the account's keys (SessionOrigin.Allows(ActionManageKeys): the
-- person's own app, a password session or a sign-in provider session; not a
-- session another device sign-in or another app's key opened, and not one
-- with no recorded origin). device_login_requests.approver_manages_keys is
-- written when a waiting request is approved, and is true for a sign-in
-- approved in advance, which only such a session may make. The session the
-- device collects copies it into auth_sessions.device_approver_manages_keys.
--
-- Adding a first password (addAccountPassword) reads it: a session opened by
-- device sign-in may add one only within ten minutes of being opened and only
-- when this records true, so a device sign-in session cannot pass the window
-- on by approving another device sign-in. NULL means not recorded and is
-- refused. That covers every row stored before this release, all past the
-- window anyway, and a request a server of the previous release approves or
-- collects during a rolling upgrade: such a device's session cannot add a
-- password, and the person signs in again once every server runs this
-- release. Nothing else reads the columns.
--
-- Both columns are nullable with no default, which adds them without
-- rewriting either table. The migration runs outside a transaction so it
-- holds one table's lock at a time, as a server of the previous release may
-- take the two tables in either order. Each statement can run again.
ALTER TABLE public.device_login_requests
    ADD COLUMN IF NOT EXISTS approver_manages_keys boolean;

ALTER TABLE public.auth_sessions
    ADD COLUMN IF NOT EXISTS device_approver_manages_keys boolean;

-- +goose Down
-- An older build reads neither column. Dropping them loses only what they
-- record, which nothing else reads.
ALTER TABLE public.auth_sessions
    DROP COLUMN IF EXISTS device_approver_manages_keys;

ALTER TABLE public.device_login_requests
    DROP COLUMN IF EXISTS approver_manages_keys;
