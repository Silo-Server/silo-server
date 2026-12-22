-- +goose Up
-- A multipart item (CD1/CD2, part1/part2) saves position_seconds on the whole
-- item. This is the same point inside last_file_id, so a rescan that changes
-- an earlier part's duration cannot move a bookmark into the wrong part. Null
-- means position_seconds is already a position inside one file, which is what
-- every row written before this column holds.
ALTER TABLE user_watch_progress
    ADD COLUMN last_file_position_seconds double precision;

-- An older server, or a writer that does not know the file, replaces the point
-- without this column. Its value would then belong to another play. A writer
-- that does set the column can trip this only by moving to another part at the
-- same local position; the whole-item position then still places that point.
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

-- +goose Down
DROP TRIGGER clear_replaced_file_position ON user_watch_progress;
DROP FUNCTION clear_replaced_file_position();
ALTER TABLE user_watch_progress DROP COLUMN last_file_position_seconds;
