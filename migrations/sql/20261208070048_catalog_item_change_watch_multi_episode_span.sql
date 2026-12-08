-- +goose Up
-- +goose StatementBegin

-- A multi-episode file's span decides which episodes it covers, and so which
-- episode cards show its badges. Scan finalization can change the span alone,
-- so the version trigger also watches it. Only the trigger's definition
-- changes: no row is read or rewritten.
CREATE OR REPLACE TRIGGER trg_catalog_item_change_media_file_update
AFTER UPDATE OF content_id, episode_id, media_folder_id, file_path, extra_id, missing_since,
    file_size, resolution, codec_video, codec_audio, audio_channels, hdr, container, bitrate,
    edition_key, video_tracks, audio_tracks, multi_episode_start, multi_episode_end
ON public.media_files
FOR EACH ROW
WHEN (
    ((old.extra_id IS NULL AND old.missing_since IS NULL) OR (new.extra_id IS NULL AND new.missing_since IS NULL))
    AND (
        old.content_id IS DISTINCT FROM new.content_id
        OR old.episode_id IS DISTINCT FROM new.episode_id
        OR old.media_folder_id IS DISTINCT FROM new.media_folder_id
        OR old.file_path IS DISTINCT FROM new.file_path
        OR (old.extra_id IS NULL) <> (new.extra_id IS NULL)
        OR (old.missing_since IS NULL) <> (new.missing_since IS NULL)
        OR old.file_size IS DISTINCT FROM new.file_size
        OR old.resolution IS DISTINCT FROM new.resolution
        OR old.codec_video IS DISTINCT FROM new.codec_video
        OR old.codec_audio IS DISTINCT FROM new.codec_audio
        OR old.audio_channels IS DISTINCT FROM new.audio_channels
        OR old.hdr IS DISTINCT FROM new.hdr
        OR old.container IS DISTINCT FROM new.container
        OR old.bitrate IS DISTINCT FROM new.bitrate
        OR old.edition_key IS DISTINCT FROM new.edition_key
        OR old.video_tracks IS DISTINCT FROM new.video_tracks
        OR old.audio_tracks IS DISTINCT FROM new.audio_tracks
        OR old.multi_episode_start IS DISTINCT FROM new.multi_episode_start
        OR old.multi_episode_end IS DISTINCT FROM new.multi_episode_end
    )
)
EXECUTE FUNCTION public.catalog_item_change_media_files();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE TRIGGER trg_catalog_item_change_media_file_update
AFTER UPDATE OF content_id, episode_id, media_folder_id, file_path, extra_id, missing_since,
    file_size, resolution, codec_video, codec_audio, audio_channels, hdr, container, bitrate,
    edition_key, video_tracks, audio_tracks
ON public.media_files
FOR EACH ROW
WHEN (
    ((old.extra_id IS NULL AND old.missing_since IS NULL) OR (new.extra_id IS NULL AND new.missing_since IS NULL))
    AND (
        old.content_id IS DISTINCT FROM new.content_id
        OR old.episode_id IS DISTINCT FROM new.episode_id
        OR old.media_folder_id IS DISTINCT FROM new.media_folder_id
        OR old.file_path IS DISTINCT FROM new.file_path
        OR (old.extra_id IS NULL) <> (new.extra_id IS NULL)
        OR (old.missing_since IS NULL) <> (new.missing_since IS NULL)
        OR old.file_size IS DISTINCT FROM new.file_size
        OR old.resolution IS DISTINCT FROM new.resolution
        OR old.codec_video IS DISTINCT FROM new.codec_video
        OR old.codec_audio IS DISTINCT FROM new.codec_audio
        OR old.audio_channels IS DISTINCT FROM new.audio_channels
        OR old.hdr IS DISTINCT FROM new.hdr
        OR old.container IS DISTINCT FROM new.container
        OR old.bitrate IS DISTINCT FROM new.bitrate
        OR old.edition_key IS DISTINCT FROM new.edition_key
        OR old.video_tracks IS DISTINCT FROM new.video_tracks
        OR old.audio_tracks IS DISTINCT FROM new.audio_tracks
    )
)
EXECUTE FUNCTION public.catalog_item_change_media_files();
-- +goose StatementEnd
