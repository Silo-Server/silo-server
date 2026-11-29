-- +goose Up
-- +goose StatementBegin
-- Issues reported on movies, series, seasons and episodes
-- (docs/architecture/media-issues.md).
--
-- An issue is one problem, admin-facing, and the unit an issue tracker plugin
-- mirrors. A report is one person's submission about it, private to that
-- person and admins. Several reports share an issue; reporters never see each
-- other's words.

-- Server-wide switch and the tracker connection new issues go to.
CREATE TABLE public.issue_settings (
    id boolean PRIMARY KEY DEFAULT true,
    enabled boolean NOT NULL DEFAULT true,
    active_tracker_connection_id text,
    revision bigint NOT NULL DEFAULT 1,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT issue_settings_singleton CHECK (id)
);
INSERT INTO public.issue_settings (id) VALUES (true);

-- issue_tracker.v1 connections. A connection names its plugin by plugin_id and
-- capability_id, which survive reinstalls. api_key_ciphertext and
-- config_ciphertext (the plugin's connection settings with the record of which
-- were saved as secret, internal/pluginsettings) are enc:v1 envelopes bound to
-- the row id; '' when empty. secrets_url is the address the secret settings
-- were saved for: they are sent nowhere else. request_integration_id borrows a request
-- server's URL and key instead (only for a request server of the same plugin;
-- checked on save). generation counts saves that change where the connection
-- points; tracker_namespace is what the plugin last said its external ids
-- belong to.
CREATE TABLE public.issue_tracker_connections (
    id text PRIMARY KEY,
    name text NOT NULL,
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    enabled boolean NOT NULL DEFAULT true,
    base_url text NOT NULL DEFAULT '',
    api_key_ciphertext text NOT NULL DEFAULT '',
    config_ciphertext text NOT NULL DEFAULT '',
    secrets_url text NOT NULL DEFAULT '',
    request_integration_id text REFERENCES public.request_integrations(id) ON DELETE SET NULL,
    match_by_email boolean NOT NULL DEFAULT false,
    tracker_namespace text NOT NULL DEFAULT '',
    generation bigint NOT NULL DEFAULT 1,
    revision bigint NOT NULL DEFAULT 1,
    last_check_at timestamptz,
    last_check_ok boolean,
    last_check_message text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT issue_tracker_connections_name_key UNIQUE (name)
);

ALTER TABLE public.issue_settings
    ADD CONSTRAINT issue_settings_active_tracker_fkey
    FOREIGN KEY (active_tracker_connection_id)
    REFERENCES public.issue_tracker_connections(id) ON DELETE SET NULL;

-- target_content_id has no FK: an issue outlives its title leaving the
-- library, with the snapshots keeping it readable and forwardable.
-- media_file_id NULL means all versions (always NULL for series and seasons).
CREATE TABLE public.media_issues (
    id text PRIMARY KEY,
    target_kind text NOT NULL,
    target_content_id text NOT NULL,
    series_content_id text,
    season_number integer,
    episode_number integer,
    numbering text NOT NULL DEFAULT '',
    title_snapshot text NOT NULL DEFAULT '',
    year_snapshot integer,
    episode_title_snapshot text NOT NULL DEFAULT '',
    episode_air_date date,
    provider_ids jsonb NOT NULL DEFAULT '{}'::jsonb,
    episode_provider_ids jsonb NOT NULL DEFAULT '{}'::jsonb,
    media_file_id bigint,
    version_snapshot jsonb,
    category text NOT NULL,
    status text NOT NULL DEFAULT 'open',
    resolution_note text NOT NULL DEFAULT '',
    resolved_by_user_id integer REFERENCES public.users(id) ON DELETE SET NULL,
    -- opened_by_user_id: the account whose report opened the issue, counted
    -- by the daily limit; never shown.
    opened_by_user_id integer REFERENCES public.users(id) ON DELETE SET NULL,
    resolved_at timestamptz,
    -- Tracker mirroring (docs/architecture/media-issues.md, "Trackers").
    tracker_connection_id text REFERENCES public.issue_tracker_connections(id) ON DELETE SET NULL,
    tracker_generation bigint,
    tracker_namespace text NOT NULL DEFAULT '',
    tracker_state text NOT NULL DEFAULT 'none',
    external_id text NOT NULL DEFAULT '',
    external_url text NOT NULL DEFAULT '',
    remote_status_seen text NOT NULL DEFAULT '',
    desired_status_gen bigint NOT NULL DEFAULT 0,
    pushed_status_gen bigint NOT NULL DEFAULT 0,
    push_attempted_status text NOT NULL DEFAULT '',
    push_attempted_gen bigint NOT NULL DEFAULT 0,
    -- push_unsettled_*: an earlier push, never confirmed, that a newer one
    -- replaced. Until push_unsettled_until the tracker showing that status is
    -- the late landing of that push, not a change made in the tracker.
    push_unsettled_status text NOT NULL DEFAULT '',
    push_unsettled_until timestamptz,
    -- tracker_create_attempted: a CreateIssue went out whose answer may not
    -- have been recorded, so the tracker may hold a copy without external_id.
    tracker_create_attempted boolean NOT NULL DEFAULT false,
    tracker_attempts integer NOT NULL DEFAULT 0,
    next_tracker_at timestamptz,
    tracker_lease_until timestamptz,
    tracker_lease_token text NOT NULL DEFAULT '',
    missing_count integer NOT NULL DEFAULT 0,
    unsupported_since timestamptz,
    last_synced_at timestamptz,
    last_tracker_error text NOT NULL DEFAULT '',
    revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT media_issues_target_kind_check CHECK (target_kind IN ('movie', 'series', 'season', 'episode')),
    CONSTRAINT media_issues_category_check CHECK (category IN ('video', 'audio', 'subtitles', 'metadata', 'version', 'other')),
    CONSTRAINT media_issues_status_check CHECK (status IN ('open', 'resolved', 'dismissed')),
    CONSTRAINT media_issues_tracker_state_check CHECK (tracker_state IN ('none', 'pending', 'sent', 'unsupported', 'failed', 'detached')),
    CONSTRAINT media_issues_version_check CHECK (media_file_id IS NULL OR target_kind IN ('movie', 'episode')),
    CONSTRAINT media_issues_note_length CHECK (char_length(resolution_note) <= 2000)
);

-- One open issue per problem: target, version (or all versions) and category.
CREATE UNIQUE INDEX media_issues_open_key
    ON public.media_issues (target_kind, target_content_id, COALESCE(media_file_id, 0), category)
    WHERE status = 'open';
CREATE INDEX media_issues_queue_idx ON public.media_issues (status, created_at DESC, id DESC);
CREATE INDEX media_issues_opened_by_idx ON public.media_issues (opened_by_user_id, created_at)
    WHERE opened_by_user_id IS NOT NULL;
CREATE INDEX media_issues_target_idx ON public.media_issues (target_content_id);
CREATE INDEX media_issues_series_idx ON public.media_issues (series_content_id)
    WHERE series_content_id IS NOT NULL;
-- Claimable tracker work: creates, status pushes, unsupported retries.
CREATE INDEX media_issues_tracker_work_idx ON public.media_issues (next_tracker_at)
    WHERE next_tracker_at IS NOT NULL;
-- Per-issue sync rotation, the longest unchecked first.
CREATE INDEX media_issues_tracker_sync_idx
    ON public.media_issues (tracker_connection_id, last_synced_at NULLS FIRST)
    WHERE tracker_state = 'sent';

-- profile_id has no FK: profile deletion removes a profile's reports in code.
-- submission_id is the client's idempotency key for create.
CREATE TABLE public.media_issue_reports (
    id text PRIMARY KEY,
    issue_id text NOT NULL REFERENCES public.media_issues(id) ON DELETE CASCADE,
    user_id integer NOT NULL REFERENCES public.users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    submission_id text NOT NULL,
    description text NOT NULL DEFAULT '',
    position_ms bigint,
    -- The version and playback session the client named, as sent (the
    -- issue's version may have been filled in, and a session's context isn't
    -- always kept), so a retry with the same submission_id is compared with
    -- them.
    submitted_media_file_id integer,
    playback_session_id text NOT NULL DEFAULT '',
    playback_context jsonb,
    client_observations jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT media_issue_reports_submission_key UNIQUE (user_id, submission_id),
    CONSTRAINT media_issue_reports_description_length CHECK (char_length(description) <= 2000),
    CONSTRAINT media_issue_reports_position_check CHECK (position_ms IS NULL OR position_ms >= 0)
);
CREATE INDEX media_issue_reports_issue_idx ON public.media_issue_reports (issue_id, created_at);
CREATE INDEX media_issue_reports_viewer_idx
    ON public.media_issue_reports (user_id, profile_id, created_at DESC, id DESC);

-- One timeline per issue, also the outbox for reporter notifications.
-- audience: 'reporters' (everyone on the issue), 'report' (one reporter and
-- admins; report_id set), 'admins'. A row addressed to one report goes with
-- it, which removes a deleted reporter's words.
CREATE TABLE public.media_issue_activity (
    id text PRIMARY KEY,
    issue_id text NOT NULL REFERENCES public.media_issues(id) ON DELETE CASCADE,
    kind text NOT NULL,
    audience text NOT NULL,
    report_id text REFERENCES public.media_issue_reports(id) ON DELETE CASCADE,
    author_kind text NOT NULL,
    author_user_id integer REFERENCES public.users(id) ON DELETE SET NULL,
    author_profile_id text NOT NULL DEFAULT '',
    body text NOT NULL DEFAULT '',
    status_from text NOT NULL DEFAULT '',
    status_to text NOT NULL DEFAULT '',
    notify_state text NOT NULL DEFAULT 'none',
    -- A pending entry is claimed by pushing notify_after past now (a lease);
    -- a failed send pushes it further (the retry), and gives up after a few.
    notify_after timestamptz NOT NULL DEFAULT now(),
    notify_attempts integer NOT NULL DEFAULT 0,
    -- The last reporter told, in (user, profile) order, so a notice to many
    -- reporters goes on where the previous pass stopped.
    notify_done_user_id integer,
    notify_done_profile_id text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT media_issue_activity_kind_check CHECK (kind IN ('comment', 'status')),
    CONSTRAINT media_issue_activity_audience_check CHECK (audience IN ('reporters', 'report', 'admins')),
    CONSTRAINT media_issue_activity_report_check CHECK ((audience = 'report') = (report_id IS NOT NULL)),
    CONSTRAINT media_issue_activity_author_check CHECK (author_kind IN ('reporter', 'admin', 'tracker', 'system')),
    CONSTRAINT media_issue_activity_notify_check CHECK (notify_state IN ('pending', 'done', 'failed', 'none')),
    CONSTRAINT media_issue_activity_body_length CHECK (char_length(body) <= 2000)
);
CREATE INDEX media_issue_activity_issue_idx ON public.media_issue_activity (issue_id, created_at, id);
-- Backs the report_id cascade and the per-report comment count.
CREATE INDEX media_issue_activity_report_idx ON public.media_issue_activity (report_id, created_at)
    WHERE report_id IS NOT NULL;
CREATE INDEX media_issue_activity_reporter_idx ON public.media_issue_activity (author_user_id, created_at)
    WHERE author_kind = 'reporter';
CREATE INDEX media_issue_activity_notify_idx ON public.media_issue_activity (notify_after, created_at, id)
    WHERE notify_state = 'pending';

-- An issue left with no reports goes too, unless a tracker may hold a copy:
-- one it filed (external_id) or one whose create went out unanswered stays
-- for the admin. The issue row is locked first so two last-report deletions
-- in parallel cannot both see the other's report and leave the issue behind:
-- the second waits, then sees a fresh snapshot.
CREATE FUNCTION public.media_issue_reports_drop_orphan_issue() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM public.media_issues WHERE id = OLD.issue_id FOR UPDATE;
    DELETE FROM public.media_issues i
    WHERE i.id = OLD.issue_id
      AND i.external_id = '' AND NOT i.tracker_create_attempted
      AND NOT EXISTS (SELECT 1 FROM public.media_issue_reports r WHERE r.issue_id = OLD.issue_id);
    -- A surviving issue changed (a withdrawal, a profile purge or an account
    -- deletion), so an ETag read before it no longer applies.
    UPDATE public.media_issues SET revision = revision + 1, updated_at = now() WHERE id = OLD.issue_id;
    RETURN NULL;
END;
$$;

CREATE TRIGGER media_issue_reports_drop_orphan_issue
    AFTER DELETE ON public.media_issue_reports
    FOR EACH ROW EXECUTE FUNCTION public.media_issue_reports_drop_orphan_issue();

-- Deleting an account locks its issues, in id order, before the cascade
-- reaches its reports. Writers that lock an issue and then one of its
-- reports (an admin delete, a reply to one report) take the same order, so
-- they wait for each other instead of deadlocking; a profile purge does the
-- same in code.
CREATE FUNCTION public.users_lock_media_issues() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM public.media_issues
    WHERE id IN (SELECT issue_id FROM public.media_issue_reports WHERE user_id = OLD.id)
    ORDER BY id FOR UPDATE;
    RETURN OLD;
END;
$$;

CREATE TRIGGER users_lock_media_issues
    BEFORE DELETE ON public.users
    FOR EACH ROW EXECUTE FUNCTION public.users_lock_media_issues();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS users_lock_media_issues ON public.users;
DROP FUNCTION IF EXISTS public.users_lock_media_issues();
DROP TRIGGER IF EXISTS media_issue_reports_drop_orphan_issue ON public.media_issue_reports;
DROP FUNCTION IF EXISTS public.media_issue_reports_drop_orphan_issue();
DROP TABLE IF EXISTS public.media_issue_activity;
DROP TABLE IF EXISTS public.media_issue_reports;
DROP TABLE IF EXISTS public.media_issues;
ALTER TABLE IF EXISTS public.issue_settings DROP CONSTRAINT IF EXISTS issue_settings_active_tracker_fkey;
DROP TABLE IF EXISTS public.issue_tracker_connections;
DROP TABLE IF EXISTS public.issue_settings;
-- +goose StatementEnd
