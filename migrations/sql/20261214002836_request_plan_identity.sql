-- +goose Up
CREATE UNIQUE INDEX request_legacy_quality ON media_request_targets(request_id, quality)
    WHERE operation_key IS NULL;
DROP INDEX idx_media_request_targets_request_quality;
ALTER TABLE media_request_targets DROP CONSTRAINT media_request_targets_quality_check,
    ADD CONSTRAINT media_request_targets_quality_check CHECK (
      quality IN ('1080p', '2160p') OR (operation_key IS NOT NULL AND quality = '')
    );

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
CREATE UNIQUE INDEX idx_media_request_targets_request_quality ON media_request_targets(request_id, quality);
DROP INDEX request_legacy_quality;
ALTER TABLE media_request_targets DROP CONSTRAINT media_request_targets_quality_check,
    ADD CONSTRAINT media_request_targets_quality_check CHECK (quality IN ('1080p','2160p'));
