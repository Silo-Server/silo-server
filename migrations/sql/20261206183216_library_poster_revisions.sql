-- +goose Up
CREATE TRIGGER media_folders_artwork_revision_gc_update
AFTER UPDATE OF poster_path ON public.media_folders
FOR EACH ROW
WHEN (OLD.poster_path IS DISTINCT FROM NEW.poster_path)
EXECUTE FUNCTION public.queue_displaced_collection_image(
    'library-posters', 'poster_path', 'poster'
);

-- +goose Down
DROP TRIGGER IF EXISTS media_folders_artwork_revision_gc_update ON public.media_folders;
