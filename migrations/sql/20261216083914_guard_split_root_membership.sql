-- +goose Up
-- A split writer locks the root override before checking for siblings.
-- Coordinate files entering that root, including restores and relinks.
-- Existing members are already protected by the writer's file row locks.
-- +goose StatementBegin
CREATE FUNCTION guard_split_root_membership() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM media_identity_overrides
    WHERE media_folder_id = NEW.media_folder_id
      AND scope = 'root' AND root_path = NEW.observed_root_path
      AND forced_tmdb_id = '' AND forced_imdb_id = '' AND forced_tvdb_id = ''
    FOR KEY SHARE;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER media_files_enter_split_root
    AFTER INSERT ON media_files
    FOR EACH ROW
    WHEN (NEW.missing_since IS NULL AND NEW.extra_id IS NULL AND NEW.observed_root_path <> '')
    EXECUTE FUNCTION guard_split_root_membership();

CREATE TRIGGER media_files_reenter_split_root
    AFTER UPDATE OF media_folder_id, observed_root_path, missing_since, extra_id ON media_files
    FOR EACH ROW
    WHEN (NEW.missing_since IS NULL AND NEW.extra_id IS NULL AND NEW.observed_root_path <> ''
          AND (OLD.missing_since IS NOT NULL OR OLD.extra_id IS NOT NULL
               OR OLD.media_folder_id IS DISTINCT FROM NEW.media_folder_id
               OR OLD.observed_root_path IS DISTINCT FROM NEW.observed_root_path))
    EXECUTE FUNCTION guard_split_root_membership();

-- +goose Down
DROP TRIGGER media_files_reenter_split_root ON media_files;
DROP TRIGGER media_files_enter_split_root ON media_files;
DROP FUNCTION guard_split_root_membership();
