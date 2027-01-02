-- +goose Up
-- A live source may number its channels itself, by their place in its
-- list (number_mode list_order), from number_start. tv_sources holds a few
-- rows, so the new check is quick.
ALTER TABLE tv_sources
    ADD COLUMN number_start integer NOT NULL DEFAULT 1,
    ADD CONSTRAINT tv_sources_number_start_check CHECK (number_start BETWEEN 1 AND 1000000),
    DROP CONSTRAINT tv_sources_number_mode_check,
    ADD CONSTRAINT tv_sources_number_mode_check CHECK (number_mode IN ('source', 'ignore', 'list_order'));

-- +goose Down
UPDATE tv_sources SET number_mode = 'source' WHERE number_mode = 'list_order';
ALTER TABLE tv_sources
    DROP CONSTRAINT tv_sources_number_mode_check,
    ADD CONSTRAINT tv_sources_number_mode_check CHECK (number_mode IN ('source', 'ignore')),
    DROP CONSTRAINT tv_sources_number_start_check,
    DROP COLUMN number_start;
