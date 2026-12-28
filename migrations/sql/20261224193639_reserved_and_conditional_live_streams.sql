-- +goose Up
-- The one limit on live streams becomes two counts: reserved streams, which are
-- given a connection first when a source is full, and conditional ones, which are
-- stopped first. Of both, 0 is none; only the conditional count can be unlimited,
-- which is -1. Reserved streams are set on the user only. A limit carries over as the conditional count, so nobody's
-- number of streams changes and nobody goes first. A user's own NULL goes on
-- inheriting from the group.
ALTER TABLE access_groups
 ADD COLUMN conditional_live_streams integer NOT NULL DEFAULT -1 CHECK (conditional_live_streams >= -1);
ALTER TABLE users
 ADD COLUMN reserved_live_streams integer NOT NULL DEFAULT 0 CHECK (reserved_live_streams >= 0),
 ADD COLUMN conditional_live_streams integer CHECK (conditional_live_streams >= -1),
 ADD COLUMN live_stream_priority integer NOT NULL DEFAULT 50 CHECK (live_stream_priority BETWEEN 0 AND 100);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION advance_access_group_configuration_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'INSERT' THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSIF ROW(NEW.id,NEW.name,NEW.description,NEW.library_ids,NEW.max_playback_quality,
 NEW.download_allowed,NEW.download_transcode_allowed,NEW.transcode_allowed,NEW.audio_transcode_allowed,
 NEW.max_streams,NEW.conditional_live_streams,NEW.max_transcodes,NEW.max_remote_stream_bitrate_kbps,NEW.max_local_stream_bitrate_kbps,
 NEW.max_profiles,NEW.allowed_permissions,NEW.requests_allowed,NEW.is_default,NEW.created_at,NEW.updated_at)
 IS DISTINCT FROM ROW(OLD.id,OLD.name,OLD.description,OLD.library_ids,OLD.max_playback_quality,
 OLD.download_allowed,OLD.download_transcode_allowed,OLD.transcode_allowed,OLD.audio_transcode_allowed,
 OLD.max_streams,OLD.conditional_live_streams,OLD.max_transcodes,OLD.max_remote_stream_bitrate_kbps,OLD.max_local_stream_bitrate_kbps,
 OLD.max_profiles,OLD.allowed_permissions,OLD.requests_allowed,OLD.is_default,OLD.created_at,OLD.updated_at) THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSE
  NEW.configuration_revision := OLD.configuration_revision;
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd

UPDATE access_groups SET conditional_live_streams = max_live_streams WHERE max_live_streams > 0;
UPDATE users SET conditional_live_streams = CASE WHEN max_live_streams = 0 THEN -1 ELSE max_live_streams END
 WHERE max_live_streams IS NOT NULL;

ALTER TABLE users DROP COLUMN max_live_streams;
ALTER TABLE access_groups DROP COLUMN max_live_streams;

-- +goose Down
-- A limit of 0 was unlimited, so an account that may have no live stream at all
-- comes back with one.
ALTER TABLE access_groups ADD COLUMN max_live_streams integer NOT NULL DEFAULT 0 CHECK (max_live_streams >= 0);
ALTER TABLE users ADD COLUMN max_live_streams integer CHECK (max_live_streams >= 0);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION advance_access_group_configuration_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'INSERT' THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSIF ROW(NEW.id,NEW.name,NEW.description,NEW.library_ids,NEW.max_playback_quality,
 NEW.download_allowed,NEW.download_transcode_allowed,NEW.transcode_allowed,NEW.audio_transcode_allowed,
 NEW.max_streams,NEW.max_live_streams,NEW.max_transcodes,NEW.max_remote_stream_bitrate_kbps,NEW.max_local_stream_bitrate_kbps,
 NEW.max_profiles,NEW.allowed_permissions,NEW.requests_allowed,NEW.is_default,NEW.created_at,NEW.updated_at)
 IS DISTINCT FROM ROW(OLD.id,OLD.name,OLD.description,OLD.library_ids,OLD.max_playback_quality,
 OLD.download_allowed,OLD.download_transcode_allowed,OLD.transcode_allowed,OLD.audio_transcode_allowed,
 OLD.max_streams,OLD.max_live_streams,OLD.max_transcodes,OLD.max_remote_stream_bitrate_kbps,OLD.max_local_stream_bitrate_kbps,
 OLD.max_profiles,OLD.allowed_permissions,OLD.requests_allowed,OLD.is_default,OLD.created_at,OLD.updated_at) THEN
  NEW.configuration_revision := nextval('access_group_configuration_revision_seq');
 ELSE
  NEW.configuration_revision := OLD.configuration_revision;
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd

UPDATE access_groups SET max_live_streams = GREATEST(conditional_live_streams, 1)
 WHERE conditional_live_streams >= 0;
-- One limit replaces two counts, so an account that set either gets what the two
-- came to, with its group's count where it set none.
UPDATE users SET max_live_streams = CASE WHEN c.conditional < 0 THEN 0 ELSE GREATEST(c.reserved + c.conditional, 1) END
 FROM (SELECT u.id, u.reserved_live_streams AS reserved,
   COALESCE(u.conditional_live_streams, g.conditional_live_streams, -1) AS conditional
  FROM users u LEFT JOIN access_groups g ON g.id = u.access_group_id AND u.role IS DISTINCT FROM 'admin'
  WHERE u.reserved_live_streams <> 0 OR u.conditional_live_streams IS NOT NULL) c
 WHERE c.id = users.id;

ALTER TABLE users DROP COLUMN live_stream_priority, DROP COLUMN conditional_live_streams, DROP COLUMN reserved_live_streams;
ALTER TABLE access_groups DROP COLUMN conditional_live_streams;
