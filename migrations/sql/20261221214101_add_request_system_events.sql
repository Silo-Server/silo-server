-- +goose Up
-- What a request_system.v1 plugin is told about the library and the people
-- behind its requests (internal/requestsystem/library and events). Like the
-- records, rows name the plugin and its capability, never an installation.

-- The turn of the one server that compares the library, and of the one that
-- delivers events, for each plugin.
CREATE TABLE request_system_turns (
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    sweep_claim text,
    sweep_until timestamptz,
    -- When the last comparison ended, and since when they have followed each
    -- other without a gap. A loss is timed only while someone was looking.
    swept_at timestamptz,
    watching_since timestamptz,
    deliver_claim text,
    deliver_until timestamptz,
    -- Calls in a row the plugin did not answer, and when to try again.
    failures integer NOT NULL DEFAULT 0,
    retry_at timestamptz,
    PRIMARY KEY (plugin_id, capability_id)
);

-- What the library held of each requested title when the plugin was last told.
CREATE TABLE request_system_library (
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    -- md5 of request_system_records.title_keys, which are too long to index.
    title text NOT NULL,
    revision bigint NOT NULL,
    -- The catalog items it was last found as. Their files are looked for in
    -- disabled libraries before a copy counts as gone.
    content_ids text[] NOT NULL,
    -- The copies the plugin knows of (library.copyOf).
    reported text[] NOT NULL,
    -- Unix seconds by copy: when one last appeared, for as long as it can
    -- stand in for another, and when one that is reported was first missed.
    arrived jsonb NOT NULL,
    missed jsonb NOT NULL,
    PRIMARY KEY (plugin_id, capability_id, title)
);

-- Events the plugin has not acknowledged. A newer event about the same thing
-- takes the place of an older one under a new ID, so a plugin that is down
-- finds one per title and person, however long that lasts.
CREATE TABLE request_system_events (
    id text PRIMARY KEY DEFAULT gen_random_uuid()::text,
    plugin_id text NOT NULL,
    capability_id text NOT NULL,
    kind text NOT NULL,
    subject text NOT NULL,
    -- No foreign key: person_removed is about someone who is gone.
    user_id integer,
    profile_id text,
    -- A RequestTitle as protojson.
    title jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0,
    retry_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT request_system_events_kind_check
        CHECK (kind IN ('library_changed', 'person_removed', 'watchlist_removed')),
    CONSTRAINT request_system_events_subject_key UNIQUE (plugin_id, capability_id, kind, subject)
);
CREATE INDEX request_system_events_retry_idx ON request_system_events (plugin_id, capability_id, retry_at);
CREATE INDEX request_system_events_person_idx ON request_system_events (user_id) WHERE user_id IS NOT NULL;

-- Who was told what about a record. Kept as long as the record: the inbox
-- rows expire before a long series is finished.
CREATE TABLE request_system_notices (
    record_id text NOT NULL REFERENCES request_system_records (id) ON DELETE CASCADE,
    dedupe_key text NOT NULL,
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    told_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (record_id, dedupe_key, user_id, profile_id)
);
-- The inbox row and its place here are written one after the other. This
-- keeps a call repeated in between from adding a second row.
CREATE UNIQUE INDEX notification_deliveries_request_record_key
    ON notification_deliveries (user_id, profile_id, (reason_flags ->> 'record_id'), (reason_flags ->> 'dedupe_key'))
    WHERE reason_flags ? 'record_id';

-- Tells the plugins that hold requests of a person who is being deleted. A
-- trigger covers every way to delete one. It runs before the row goes, holding
-- its lock, so it sees every request committed until then.
-- +goose StatementBegin
CREATE FUNCTION public.request_system_person_removed() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    account integer;
    profile text := '';
BEGIN
    IF TG_TABLE_NAME = 'users' THEN
        account := OLD.id;
    ELSE
        account := OLD.user_id;
        profile := OLD.id;
        -- The account is going too, and its own event covers its profiles.
        IF NOT EXISTS (SELECT 1 FROM public.users u WHERE u.id = account) THEN
            RETURN OLD;
        END IF;
    END IF;
    INSERT INTO public.request_system_events AS e (plugin_id, capability_id, kind, subject, user_id, profile_id)
        SELECT DISTINCT r.plugin_id, r.capability_id, 'person_removed', account || ':' || profile, account, profile
        FROM public.request_system_records r
        WHERE r.user_id = account AND (profile = '' OR r.profile_id = profile)
    ON CONFLICT (plugin_id, capability_id, kind, subject) DO UPDATE
        SET id = gen_random_uuid()::text, created_at = now(), attempts = 0, retry_at = now();
    -- Locked in the order a delivery locks them (events.Outbox).
    DELETE FROM public.request_system_events e USING (
        SELECT id FROM public.request_system_events
        WHERE kind = 'watchlist_removed' AND user_id = account AND (profile = '' OR profile_id = profile)
        ORDER BY kind, subject FOR UPDATE
    ) gone WHERE e.id = gone.id;
    RETURN OLD;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER users_request_system_person_removed
    BEFORE DELETE ON public.users FOR EACH ROW EXECUTE FUNCTION public.request_system_person_removed();
CREATE TRIGGER user_profiles_request_system_person_removed
    BEFORE DELETE ON public.user_profiles FOR EACH ROW EXECUTE FUNCTION public.request_system_person_removed();

-- +goose Down
DROP TRIGGER user_profiles_request_system_person_removed ON public.user_profiles;
DROP TRIGGER users_request_system_person_removed ON public.users;
DROP FUNCTION public.request_system_person_removed();
DROP INDEX notification_deliveries_request_record_key;
DROP TABLE request_system_notices;
DROP TABLE request_system_events;
DROP TABLE request_system_library;
DROP TABLE request_system_turns;
