-- +goose Up
-- A scheduled channel's logo over its picture. on_screen_logo is how it shows
-- (internal/tv OnScreenLogo), or NULL when an administrator never set it.
-- on_screen_logo_ref is the storage key of an image shown in place of the
-- channel's logo (artwork_ref), or '' to use the logo. The client draws both:
-- nothing here changes a stream or starts a transcode.
ALTER TABLE tv_channels
    ADD COLUMN on_screen_logo jsonb,
    ADD COLUMN on_screen_logo_ref text NOT NULL DEFAULT '',
    ADD CONSTRAINT tv_channels_on_screen_logo_check
        CHECK (on_screen_logo IS NULL OR jsonb_typeof(on_screen_logo) = 'object');

-- +goose Down
ALTER TABLE tv_channels
    DROP COLUMN on_screen_logo_ref,
    DROP COLUMN on_screen_logo;
