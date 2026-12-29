-- +goose Up
-- Issue trackers that relay messages (docs/architecture/media-issues.md,
-- "Trackers"): comments shared with the tracker, its messages read back, and
-- the state that makes filing and status changes safe to retry.

-- relay_comments shares comments with the tracker; show_tracker_messages lets
-- reporters see the tracker's messages written for them. Both are off until
-- an administrator turns them on. tracker_categories and relays_messages are
-- what the plugin last declared (NULL categories: every category), kept so
-- intake can decide without starting the plugin.
ALTER TABLE public.issue_tracker_connections
    ADD COLUMN relay_comments boolean NOT NULL DEFAULT false,
    ADD COLUMN show_tracker_messages boolean NOT NULL DEFAULT false,
    ADD COLUMN tracker_categories text[],
    ADD COLUMN relays_messages boolean NOT NULL DEFAULT false;

-- filing_ref is the idempotency key of the current filing attempt, kept
-- across retries and replaced only once the tracker confirmed the attempt
-- left no copy. filing_source_report_id is the report whose words that
-- attempt sends (no FK: a withdrawn report leaves it dangling on purpose,
-- which the worker checks). filing_seq counts refs the tracker confirmed left
-- no copy; each ref derives from the server's identity, the issue and this
-- count, so a restore that rolls back an attempt sends the same ref again.
-- filing_held is set while the tracker's last answer
-- to the attempt was "held": it asked an administrator to check, so their
-- Retry sends the create as confirmed; after any other failure Retry still
-- sends an unconfirmed create as unconfirmed. message_seq orders the comments relayed for the
-- issue; next_message_at is when relayed comments are due; message_cursor and
-- messages_synced_at track reading the tracker's messages.
-- messages_read_mark names the credentials the issue's messages were last read
-- through under (the connection's generation and the revision of a request
-- server it borrows from), set when a create is first attempted and cleared by
-- a restore: messages read under other credentials, until a read reaches the
-- end, are for administrators only, since they may quote a credential the
-- connection no longer has.
-- tracker_generation_rebase is set by a restore: the tracker may hold newer
-- status generations than the restored copy. tracker_note is the last note the
-- tracker reported for administrators (TrackerIssueState.note), so each new
-- one is added to the timeline once.
ALTER TABLE public.media_issues
    ADD COLUMN filing_ref text NOT NULL DEFAULT '',
    ADD COLUMN filing_source_report_id text,
    ADD COLUMN filing_held boolean NOT NULL DEFAULT false,
    ADD COLUMN filing_seq integer NOT NULL DEFAULT 0,
    ADD COLUMN message_seq bigint NOT NULL DEFAULT 0,
    ADD COLUMN next_message_at timestamptz,
    ADD COLUMN message_cursor text NOT NULL DEFAULT '',
    ADD COLUMN messages_synced_at timestamptz,
    ADD COLUMN messages_read_mark text NOT NULL DEFAULT '',
    ADD COLUMN tracker_generation_rebase boolean NOT NULL DEFAULT false,
    ADD COLUMN tracker_note text NOT NULL DEFAULT '';

-- A create sent before filing_ref existed was keyed on the issue id (the SDK's
-- fallback), so one whose answer is still unknown keeps that key and is
-- resent as unconfirmed, never under a new one.
UPDATE public.media_issues SET filing_ref = id::text
WHERE tracker_create_attempted AND filing_ref = '';

CREATE INDEX media_issues_message_work_idx ON public.media_issues (next_message_at)
    WHERE next_message_at IS NOT NULL;
CREATE INDEX media_issues_message_sync_idx
    ON public.media_issues (tracker_connection_id, messages_synced_at NULLS FIRST)
    WHERE tracker_state = 'sent';

-- author_name names a tracker message's author: the connection's name when it
-- was read.
ALTER TABLE public.media_issue_activity
    ADD COLUMN author_name text NOT NULL DEFAULT '';

-- Comments queued for the tracker. A row points at its source, a timeline
-- comment or a joining report, and holds no copy of the text: withdrawing the
-- report or purging the profile removes the row with its source, so nothing a
-- reporter took back leaves Silo later. Each row is bound to the connection
-- and the tracker namespace it was queued for, and is sent only while the
-- issue still mirrors to that tracker and the connection still shares
-- comments.
CREATE TABLE public.media_issue_tracker_outbox (
    id text PRIMARY KEY,
    issue_id text NOT NULL REFERENCES public.media_issues(id) ON DELETE CASCADE,
    seq bigint NOT NULL,
    activity_id text REFERENCES public.media_issue_activity(id) ON DELETE CASCADE,
    report_id text REFERENCES public.media_issue_reports(id) ON DELETE CASCADE,
    connection_id text NOT NULL,
    tracker_namespace text NOT NULL,
    state text NOT NULL DEFAULT 'pending',
    attempts integer NOT NULL DEFAULT 0,
    next_at timestamptz NOT NULL DEFAULT now(),
    external_message_id text NOT NULL DEFAULT '',
    last_error text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT media_issue_tracker_outbox_source_check CHECK (num_nonnulls(activity_id, report_id) = 1),
    CONSTRAINT media_issue_tracker_outbox_state_check CHECK (state IN ('pending', 'sent', 'failed', 'canceled')),
    CONSTRAINT media_issue_tracker_outbox_seq_key UNIQUE (issue_id, seq)
);
CREATE INDEX media_issue_tracker_outbox_pending_idx ON public.media_issue_tracker_outbox (issue_id, seq)
    WHERE state = 'pending';
CREATE INDEX media_issue_tracker_outbox_activity_idx ON public.media_issue_tracker_outbox (activity_id)
    WHERE activity_id IS NOT NULL;
CREATE INDEX media_issue_tracker_outbox_report_idx ON public.media_issue_tracker_outbox (report_id)
    WHERE report_id IS NOT NULL;

-- Reporters' words queued for a tracker, counted against the account's daily
-- writes. What reached a tracker can't be taken back, so withdrawing the
-- report doesn't remove its row; activity_id names a shared comment (no FK:
-- it outlives the comment), which is then counted here, not twice. Rows older
-- than a day are pruned as the account shares more.
CREATE TABLE public.media_issue_tracker_shares (
    user_id integer NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    activity_id text,
    shared_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX media_issue_tracker_shares_user_idx ON public.media_issue_tracker_shares (user_id, shared_at);

-- Tracker messages already read, so a replayed page never writes one twice.
-- It outlives the timeline cap: a message read but not shown still counts.
CREATE TABLE public.media_issue_tracker_inbound (
    issue_id text NOT NULL REFERENCES public.media_issues(id) ON DELETE CASCADE,
    external_message_id text NOT NULL,
    activity_id text,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, external_message_id)
);

-- +goose Down
DROP TABLE IF EXISTS public.media_issue_tracker_inbound;
DROP TABLE IF EXISTS public.media_issue_tracker_shares;
DROP TABLE IF EXISTS public.media_issue_tracker_outbox;
ALTER TABLE public.media_issue_activity DROP COLUMN IF EXISTS author_name;
DROP INDEX IF EXISTS public.media_issues_message_sync_idx;
DROP INDEX IF EXISTS public.media_issues_message_work_idx;
ALTER TABLE public.media_issues
    DROP COLUMN IF EXISTS tracker_note,
    DROP COLUMN IF EXISTS tracker_generation_rebase,
    DROP COLUMN IF EXISTS messages_read_mark,
    DROP COLUMN IF EXISTS messages_synced_at,
    DROP COLUMN IF EXISTS message_cursor,
    DROP COLUMN IF EXISTS next_message_at,
    DROP COLUMN IF EXISTS message_seq,
    DROP COLUMN IF EXISTS filing_seq,
    DROP COLUMN IF EXISTS filing_held,
    DROP COLUMN IF EXISTS filing_source_report_id,
    DROP COLUMN IF EXISTS filing_ref;
ALTER TABLE public.issue_tracker_connections
    DROP COLUMN IF EXISTS relays_messages,
    DROP COLUMN IF EXISTS tracker_categories,
    DROP COLUMN IF EXISTS show_tracker_messages,
    DROP COLUMN IF EXISTS relay_comments;
