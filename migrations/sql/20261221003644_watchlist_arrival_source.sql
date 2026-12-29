-- +goose Up
-- A per-account SQLite watchlist can commit a new promotion before this
-- database records it. Keep the source token so fanout can match the entry.
-- Older records expire through normal notification retention.
ALTER TABLE public.watchlist_title_promotions ADD COLUMN promotion_source text;

-- +goose Down
ALTER TABLE public.watchlist_title_promotions DROP COLUMN promotion_source;
