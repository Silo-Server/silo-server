-- +goose Up
ALTER TABLE media_request_targets
    ADD COLUMN operation_key text UNIQUE,
    ADD COLUMN dispatch text NOT NULL DEFAULT '',
    ADD COLUMN variant text NOT NULL DEFAULT '',
    ADD COLUMN job jsonb,
    ADD COLUMN attempt integer NOT NULL DEFAULT 0,
    ADD CONSTRAINT request_operation_shape CHECK (
      (operation_key IS NULL AND dispatch = '' AND job IS NULL) OR
      (operation_key IS NOT NULL AND operation_key <> '' AND job IS NOT NULL AND
       dispatch IN ('prepared','sending','uncertain','accepted','rejected','verified'))
    );
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE media_request_targets DROP COLUMN operation_key, DROP COLUMN dispatch,
    DROP COLUMN variant, DROP COLUMN job, DROP COLUMN attempt;
