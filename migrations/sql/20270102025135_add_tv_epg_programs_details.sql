-- +goose Up
-- More of what a guide document says of a live channel's program: its full
-- date, and the pictures it names by type (still, backdrop, poster), whose
-- addresses are encrypted together as icon_ciphertext is alone. The two flags
-- say what the encrypted value holds, so that a guide page knows without
-- opening it. A scheduled slot leaves them at their defaults. PostgreSQL adds
-- each column without rewriting the table. The next guide refresh fills them.
ALTER TABLE public.tv_epg_programs
    ADD COLUMN release_date date,
    ADD COLUMN images_ciphertext text NOT NULL DEFAULT '',
    ADD COLUMN has_wide_image boolean NOT NULL DEFAULT false,
    ADD COLUMN has_poster boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE public.tv_epg_programs
    DROP COLUMN has_poster,
    DROP COLUMN has_wide_image,
    DROP COLUMN images_ciphertext,
    DROP COLUMN release_date;
