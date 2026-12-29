-- +goose Up
-- A release claim can finish while one SQLite profile is unavailable.
-- The retry belongs to the promotion and expires or disappears with it.
ALTER TABLE public.watchlist_title_promotions ADD COLUMN retry_at timestamptz;
CREATE INDEX watchlist_title_promotions_retry_idx ON public.watchlist_title_promotions (retry_at)
    WHERE retry_at IS NOT NULL;

-- +goose Down
ALTER TABLE public.watchlist_title_promotions DROP COLUMN retry_at;
