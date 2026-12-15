-- +goose Up
-- Tie a promoted library row to the exact title entry it replaced. Normal
-- library entries use their own row version and need no backfill.
ALTER TABLE public.user_watchlist ADD COLUMN promotion_source text;

-- +goose Down
ALTER TABLE public.user_watchlist DROP COLUMN promotion_source;
