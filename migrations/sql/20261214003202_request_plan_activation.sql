-- +goose Up
-- Keep old writers on the legacy representation until all nodes can read plans.
ALTER TABLE request_routing
    ADD COLUMN plan_movies boolean NOT NULL DEFAULT false,
    ADD COLUMN plan_series boolean NOT NULL DEFAULT false;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM media_request_targets WHERE operation_key IS NOT NULL) THEN
   RAISE EXCEPTION 'A plan-aware server is required for stored request operations';
 END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE request_routing DROP COLUMN plan_movies, DROP COLUMN plan_series;
