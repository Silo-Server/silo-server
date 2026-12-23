-- +goose Up
-- The titles whose last write to a Meilisearch index Silo has not seen finish.
-- An incremental sync skips a title the index already holds only when no Silo
-- write of it can still apply; a title with a row here is written in full, as
-- before. task_uid is the Meilisearch task known to carry the title's only write
-- that may still apply, and NULL when it is unknown which writes may still
-- apply. A rebuild's publish deletes the rows of every index but the new active
-- one.
-- +goose StatementBegin
CREATE TABLE public.catalog_search_unconfirmed_writes (
    provider text NOT NULL,
    index_uid text NOT NULL,
    content_id text NOT NULL,
    task_uid bigint,
    CONSTRAINT catalog_search_unconfirmed_writes_pkey PRIMARY KEY (provider, index_uid, content_id)
);
-- +goose StatementEnd

-- +goose Down
DROP TABLE IF EXISTS public.catalog_search_unconfirmed_writes;
