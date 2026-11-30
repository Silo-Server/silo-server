-- +goose Up
-- file_order 'order': the show's files are named in the order it follows
-- (its order_id), before any layout renumbers it.
ALTER TABLE public.series_episode_orders
    DROP CONSTRAINT IF EXISTS series_episode_orders_file_order_check,
    ADD CONSTRAINT series_episode_orders_file_order_check
        CHECK (file_order IN ('', 'tvdb', 'tmdb', 'order'));

-- +goose Down
UPDATE public.series_episode_orders SET file_order = '' WHERE file_order = 'order';
ALTER TABLE public.series_episode_orders
    DROP CONSTRAINT IF EXISTS series_episode_orders_file_order_check,
    ADD CONSTRAINT series_episode_orders_file_order_check
        CHECK (file_order IN ('', 'tvdb', 'tmdb'));
