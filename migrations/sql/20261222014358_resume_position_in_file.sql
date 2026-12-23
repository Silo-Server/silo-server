-- +goose Up
-- A multipart item (CD1/CD2, part1/part2) saves position_seconds on the whole
-- item. This is the same point inside last_file_id, so a rescan that changes
-- an earlier part's duration cannot move a bookmark into the wrong part. Null
-- means the writer did not know the part. duration_seconds then tells what
-- position_seconds counts on: the length of one file, or else the whole item.
-- Rows from before this column need no backfill. Two kinds can read wrong, and
-- nothing in them says so: a multipart movie a watch provider import saved
-- against its longest part, and a Jellyfin play of a part that never stopped,
-- which names no file or the part last stopped.
ALTER TABLE user_watch_progress
    ADD COLUMN last_file_position_seconds double precision;

-- An older server, or a writer that does not know the file, replaces the point
-- without this column. Its value would then belong to another play. A writer
-- that does set the column trips this when the local position is unchanged but
-- the file, position or duration is not, as on a move to another part or copy.
-- The whole-item position then places the point until the next write.
-- +goose StatementBegin
CREATE FUNCTION clear_replaced_file_position() RETURNS trigger AS $$
BEGIN
    NEW.last_file_position_seconds := NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd
CREATE TRIGGER clear_replaced_file_position
    BEFORE UPDATE ON user_watch_progress
    FOR EACH ROW WHEN (NEW.last_file_position_seconds = OLD.last_file_position_seconds
                       AND (NEW.position_seconds IS DISTINCT FROM OLD.position_seconds
                            OR NEW.duration_seconds IS DISTINCT FROM OLD.duration_seconds
                            OR NEW.last_file_id IS DISTINCT FROM OLD.last_file_id))
    EXECUTE FUNCTION clear_replaced_file_position();

-- normalized_request.multipart_start is the server's own record of a start: the
-- part that plays and the saved point it must not replace yet. An older server
-- rewrites the request on a replan and leaves out a key it does not know.
-- +goose StatementBegin
CREATE FUNCTION keep_multipart_start() RETURNS trigger AS $$
BEGIN
    NEW.normalized_request := jsonb_set(NEW.normalized_request, '{multipart_start}', OLD.normalized_request->'multipart_start');
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd
CREATE TRIGGER keep_multipart_start
    BEFORE UPDATE OF normalized_request ON playback_v3_attempts
    FOR EACH ROW WHEN (OLD.normalized_request ? 'multipart_start' AND NOT NEW.normalized_request ? 'multipart_start')
    EXECUTE FUNCTION keep_multipart_start();

-- +goose Down
DROP TRIGGER keep_multipart_start ON playback_v3_attempts;
DROP FUNCTION keep_multipart_start();
DROP TRIGGER clear_replaced_file_position ON user_watch_progress;
DROP FUNCTION clear_replaced_file_position();
ALTER TABLE user_watch_progress DROP COLUMN last_file_position_seconds;
