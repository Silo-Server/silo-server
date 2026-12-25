-- +goose Up
-- A row is an invite for one person without an account until it is claimed, then
-- that person's seat in the party. Only hashes of the invite and pass are kept.
CREATE TABLE watch_together_guests (
    id                  uuid PRIMARY KEY,
    room_id             text NOT NULL REFERENCES watch_together_rooms(id) ON DELETE CASCADE,
    host_user_id        integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_profile_id     text NOT NULL,
    invite_hash         bytea NOT NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    expires_at          timestamptz NOT NULL,
    claimed_at          timestamptz,
    display_name        text NOT NULL DEFAULT '',
    pass_hash           bytea,
    ended_at            timestamptz,
    end_reason          text NOT NULL DEFAULT '',
    CONSTRAINT watch_together_guests_claim_check
        CHECK ((claimed_at IS NULL) = (pass_hash IS NULL)),
    CONSTRAINT watch_together_guests_end_check
        CHECK ((ended_at IS NULL) = (end_reason = ''))
);
CREATE UNIQUE INDEX watch_together_guests_invite_hash_key ON watch_together_guests (invite_hash);
CREATE UNIQUE INDEX watch_together_guests_pass_hash_key ON watch_together_guests (pass_hash) WHERE pass_hash IS NOT NULL;
CREATE INDEX idx_watch_together_guests_room_id ON watch_together_guests (room_id);
CREATE INDEX idx_watch_together_guests_host_user_id ON watch_together_guests (host_user_id);
CREATE INDEX idx_watch_together_guests_open ON watch_together_guests (id) WHERE ended_at IS NULL;

-- One row per start attempt of a guest's stream. No foreign keys on purpose: the
-- row must survive deletion of the account, room or media file, because it is
-- then the only record of the session ID to deny. Facts are written once; only
-- session_id, revoked_at and ended_at change later.
CREATE TABLE watch_together_guest_streams (
    attempt_id            text PRIMARY KEY,
    guest_id              uuid NOT NULL,
    room_id               text NOT NULL,
    host_user_id          bigint NOT NULL,
    host_profile_id       text NOT NULL,
    host_login_session_id text NOT NULL,
    display_name          text NOT NULL,
    file_id               bigint NOT NULL,
    selection_revision    bigint NOT NULL,
    start_position        double precision NOT NULL,
    session_id            uuid,               -- set before the attempt is saved
    created_at            timestamptz NOT NULL DEFAULT now(),
    revoked_at            timestamptz,        -- authority gone, for good
    ended_at              timestamptz         -- session ended and its deny marker confirmed
);
CREATE UNIQUE INDEX watch_together_guest_streams_current_key ON watch_together_guest_streams (guest_id)
    WHERE revoked_at IS NULL AND ended_at IS NULL;
CREATE UNIQUE INDEX watch_together_guest_streams_session_id_key ON watch_together_guest_streams (session_id)
    WHERE session_id IS NOT NULL;
CREATE INDEX idx_watch_together_guest_streams_open ON watch_together_guest_streams (created_at, attempt_id)
    WHERE ended_at IS NULL;

ALTER TABLE access_groups ADD COLUMN IF NOT EXISTS watch_party_guests_allowed boolean NOT NULL DEFAULT true;
ALTER TABLE users ADD COLUMN IF NOT EXISTS watch_party_guests_allowed boolean;  -- NULL inherits the group

-- Keep access-group ETags accurate when the guest permission changes.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION advance_access_group_configuration_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'INSERT' THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSIF ROW(NEW.id,NEW.name,NEW.description,NEW.library_ids,NEW.max_playback_quality,
 NEW.download_allowed,NEW.download_transcode_allowed,NEW.transcode_allowed,NEW.audio_transcode_allowed,
 NEW.max_streams,NEW.max_transcodes,NEW.max_remote_stream_bitrate_kbps,NEW.max_local_stream_bitrate_kbps,
 NEW.max_profiles,NEW.allowed_permissions,NEW.requests_allowed,NEW.watch_party_guests_allowed,NEW.is_default,NEW.created_at,NEW.updated_at)
 IS DISTINCT FROM ROW(OLD.id,OLD.name,OLD.description,OLD.library_ids,OLD.max_playback_quality,
 OLD.download_allowed,OLD.download_transcode_allowed,OLD.transcode_allowed,OLD.audio_transcode_allowed,
 OLD.max_streams,OLD.max_transcodes,OLD.max_remote_stream_bitrate_kbps,OLD.max_local_stream_bitrate_kbps,
 OLD.max_profiles,OLD.allowed_permissions,OLD.requests_allowed,OLD.watch_party_guests_allowed,OLD.is_default,OLD.created_at,OLD.updated_at) THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSE
  NEW.configuration_revision := OLD.configuration_revision;
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd

-- Losing the feature ends seats and invites in the same transaction, whichever
-- code path wrote it.
-- +goose StatementBegin
CREATE FUNCTION end_watch_party_guests_switched_off() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE watch_together_guests SET ended_at = now(), end_reason = 'disabled' WHERE ended_at IS NULL;
    RETURN NULL;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION end_watch_party_guests_not_allowed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE watch_together_guests g SET ended_at = now(), end_reason = 'not_allowed'
    FROM users u LEFT JOIN access_groups ag ON ag.id = u.access_group_id AND u.role <> 'admin'
    WHERE g.ended_at IS NULL AND g.host_user_id = u.id
      AND CASE TG_TABLE_NAME WHEN 'users' THEN u.id = NEW.id ELSE u.access_group_id = NEW.id END
      AND NOT (u.enabled AND COALESCE(u.watch_party_guests_allowed, ag.watch_party_guests_allowed, true));
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER watch_party_guests_switched_off AFTER INSERT OR UPDATE ON server_settings FOR EACH ROW
    WHEN (NEW.key = 'watch_party.guests_enabled' AND lower(btrim(NEW.value)) IS DISTINCT FROM 'true')
    EXECUTE FUNCTION end_watch_party_guests_switched_off();
CREATE TRIGGER watch_party_guests_switch_removed AFTER DELETE ON server_settings FOR EACH ROW
    WHEN (OLD.key = 'watch_party.guests_enabled') EXECUTE FUNCTION end_watch_party_guests_switched_off();
CREATE TRIGGER watch_party_guests_user_not_allowed
    AFTER UPDATE OF enabled, role, access_group_id, watch_party_guests_allowed ON users FOR EACH ROW
    EXECUTE FUNCTION end_watch_party_guests_not_allowed();
CREATE TRIGGER watch_party_guests_group_not_allowed
    AFTER UPDATE OF watch_party_guests_allowed ON access_groups FOR EACH ROW
    WHEN (OLD.watch_party_guests_allowed AND NOT NEW.watch_party_guests_allowed)
    EXECUTE FUNCTION end_watch_party_guests_not_allowed();

-- +goose Down
DROP TRIGGER watch_party_guests_group_not_allowed ON access_groups;
DROP TRIGGER watch_party_guests_user_not_allowed ON users;
DROP TRIGGER watch_party_guests_switch_removed ON server_settings;
DROP TRIGGER watch_party_guests_switched_off ON server_settings;
DROP FUNCTION end_watch_party_guests_not_allowed();
DROP FUNCTION end_watch_party_guests_switched_off();
DROP TABLE watch_together_guest_streams;
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION advance_access_group_configuration_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'INSERT' THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSIF ROW(NEW.id,NEW.name,NEW.description,NEW.library_ids,NEW.max_playback_quality,
 NEW.download_allowed,NEW.download_transcode_allowed,NEW.transcode_allowed,NEW.audio_transcode_allowed,
 NEW.max_streams,NEW.max_transcodes,NEW.max_remote_stream_bitrate_kbps,NEW.max_local_stream_bitrate_kbps,
 NEW.max_profiles,NEW.allowed_permissions,NEW.requests_allowed,NEW.is_default,NEW.created_at,NEW.updated_at)
 IS DISTINCT FROM ROW(OLD.id,OLD.name,OLD.description,OLD.library_ids,OLD.max_playback_quality,
 OLD.download_allowed,OLD.download_transcode_allowed,OLD.transcode_allowed,OLD.audio_transcode_allowed,
 OLD.max_streams,OLD.max_transcodes,OLD.max_remote_stream_bitrate_kbps,OLD.max_local_stream_bitrate_kbps,
 OLD.max_profiles,OLD.allowed_permissions,OLD.requests_allowed,OLD.is_default,OLD.created_at,OLD.updated_at) THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSE
  NEW.configuration_revision := OLD.configuration_revision;
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd
ALTER TABLE users DROP COLUMN watch_party_guests_allowed;
ALTER TABLE access_groups DROP COLUMN watch_party_guests_allowed;
DROP TABLE watch_together_guests;
