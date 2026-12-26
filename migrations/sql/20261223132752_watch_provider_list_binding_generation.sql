-- +goose Up
ALTER TABLE public.watch_provider_connections
    ADD COLUMN list_binding_generation bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE public.watch_provider_connections DROP COLUMN list_binding_generation;
