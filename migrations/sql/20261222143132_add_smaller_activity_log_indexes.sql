-- +goose Up
-- Smaller replacements for three activity_log indexes. These parents are
-- metadata only: activitylog.ReplaceIndexes builds their partitions
-- concurrently after the nightly log cleanup, then drops the indexes they
-- replace.
--
-- Rows arrive in time order. In a descending index that is always its left
-- edge, where every page splits in half and stays half empty; ascending, pages
-- fill up. Read backward it returns newest first just the same.
CREATE INDEX activity_log_time_idx ON ONLY activity_log ("timestamp", id);
-- Most requests belong to no playback session, which the log stores as ''.
CREATE INDEX activity_log_playback_session_idx ON ONLY activity_log (playback_session_id, "timestamp" DESC) WHERE playback_session_id <> '';
-- A request ID is unique and only looked up whole, so its hash is enough.
CREATE INDEX activity_log_request_idx ON ONLY activity_log USING hash (request_id) WHERE request_id <> '';

-- +goose Down
CREATE INDEX IF NOT EXISTS idx_activity_log_timestamp_id ON activity_log ("timestamp" DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_activity_log_playback_session_id ON activity_log (playback_session_id, "timestamp" DESC);
CREATE INDEX IF NOT EXISTS idx_activity_log_request_id ON activity_log (request_id, "timestamp" DESC);
DROP INDEX activity_log_request_idx;
DROP INDEX activity_log_playback_session_idx;
DROP INDEX activity_log_time_idx;
