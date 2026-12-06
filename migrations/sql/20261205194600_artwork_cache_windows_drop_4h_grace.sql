-- +goose Up
-- The grace default is 6 hours. A deployment that stored the old 4-hour default keeps reading 4 hours
-- from its row, so its grace stays shorter than the retention the collector assumes. The row goes, and
-- the setting reads its default again.
DELETE FROM public.server_settings
WHERE key = 's3.metadata_presign_expiry' AND value = '4h';

-- +goose Down
-- The deleted 4h row is not recreated: on the old code an absent row reads as
-- its 4h default (LoadFromDB in internal/config/db_loader.go).
