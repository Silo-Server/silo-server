-- +goose NO TRANSACTION

-- +goose Up
-- Issue notices tell each reporter once per timeline entry
-- (issue.resolved, issue.dismissed, issue.reply; docs/architecture/media-issues.md).
-- The key is the account, the profile and the entry's id in reason_flags, so
-- a delivery pass that died is safe to run again.
--
-- The index is built concurrently so inbox reads and delivery inserts keep
-- running. The migration only runs when it is not yet recorded, so an index
-- found here is the possibly invalid leftover of an interrupted build.
DROP INDEX CONCURRENTLY IF EXISTS public.notification_deliveries_issue_activity_key;

CREATE UNIQUE INDEX CONCURRENTLY notification_deliveries_issue_activity_key
    ON public.notification_deliveries (user_id, profile_id, (reason_flags->>'activity_id'))
    WHERE type IN ('issue.resolved', 'issue.dismissed', 'issue.reply');

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.notification_deliveries_issue_activity_key;
