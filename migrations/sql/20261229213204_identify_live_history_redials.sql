-- +goose Up
-- An ingest numbers its own redials. Older rows cannot identify which
-- redials two sessions shared, so leave their ingest unknown.
ALTER TABLE public.tv_live_history
    ADD COLUMN IF NOT EXISTS ingest_id text,
    ADD COLUMN IF NOT EXISTS join_redials integer NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE public.tv_live_history
    DROP COLUMN IF EXISTS join_redials,
    DROP COLUMN IF EXISTS ingest_id;
