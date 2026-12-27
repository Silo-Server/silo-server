-- +goose Up
-- Keep library presence separate from notification delivery. Existing
-- fulfillment stamps are also read as history, including during upgrades.
ALTER TABLE public.media_requests ADD COLUMN was_available boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE public.media_requests DROP COLUMN was_available;
