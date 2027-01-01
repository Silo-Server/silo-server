-- +goose Up
-- The directors, cast, writers and keywords a profile's taste leans on, with
-- their weights. An empty value, as every row has until its next refresh,
-- ranks without them.
ALTER TABLE public.user_taste_profiles
    ADD COLUMN taste_terms jsonb NOT NULL DEFAULT '{}'::jsonb;

-- +goose Down
ALTER TABLE public.user_taste_profiles
    DROP COLUMN taste_terms;
