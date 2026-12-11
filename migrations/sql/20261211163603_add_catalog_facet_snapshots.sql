-- +goose Up
-- +goose StatementBegin
-- Catalog facet snapshots: each library's filter-list values, so a genre,
-- studio, resolution or track-language list over whole libraries is an
-- indexed read instead of a pass over every title or present file in them.
-- The API servers build them in the background
-- (internal/catalog/facet_snapshot.go) and read them with the same ORDER BY
-- and LIMIT as the live queries, so the database's collation decides which
-- values a capped list keeps on either path.
--
-- One row per library says when its snapshot was built and whether a scan or
-- an edit changed the library since. A build replaces the library's value
-- rows and this row in one transaction, so a reader sees one build or the
-- other, never a mix. Deleting a library deletes its rows here and, through
-- storage_folder_id, the file values other libraries hold from its files.
CREATE TABLE public.catalog_facet_snapshots (
    media_folder_id integer     PRIMARY KEY REFERENCES public.media_folders (id) ON DELETE CASCADE,
    built_at        timestamptz,                -- start of the last successful build; NULL before the first
    changed_at      timestamptz,                -- first change since the last build; NULL when none
    marked_at       timestamptz,                -- latest change, so one made during a build outlives it
    last_attempt_at timestamptz,
    last_status     text        NOT NULL DEFAULT '', -- 'ok' | 'error'
    last_error      text        NOT NULL DEFAULT ''
);

-- The genre, studio, network, country, original language, content rating and
-- year values of a library's titles, per item type: the first 1,000 of each
-- in the database's collation (every year), trimmed.
CREATE TABLE public.catalog_facet_snapshot_columns (
    media_folder_id integer NOT NULL REFERENCES public.catalog_facet_snapshots (media_folder_id) ON DELETE CASCADE,
    facet           text    NOT NULL,
    item_type       text    NOT NULL,
    value           text    NOT NULL,
    PRIMARY KEY (media_folder_id, facet, item_type, value)
);

-- The resolution, audio and subtitle language values of the present files of
-- a library's titles, per item type, tagged with the library the file is
-- stored in and its playback-quality rank, so a viewer's file access and
-- quality ceiling still apply.
CREATE TABLE public.catalog_facet_snapshot_files (
    media_folder_id   integer  NOT NULL REFERENCES public.catalog_facet_snapshots (media_folder_id) ON DELETE CASCADE,
    facet             text     NOT NULL,
    item_type         text     NOT NULL,
    storage_folder_id integer  NOT NULL REFERENCES public.media_folders (id) ON DELETE CASCADE,
    quality_rank      smallint NOT NULL,
    value             text     NOT NULL,
    resolution_order  bigint   NOT NULL DEFAULT 0,
    PRIMARY KEY (media_folder_id, facet, item_type, storage_folder_id, quality_rank, value)
);
-- Serves the cascade from a deleted library and the lookup of the libraries
-- holding files stored in a changed one.
CREATE INDEX catalog_facet_snapshot_files_storage_folder
    ON public.catalog_facet_snapshot_files (storage_folder_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.catalog_facet_snapshot_files;
DROP TABLE IF EXISTS public.catalog_facet_snapshot_columns;
DROP TABLE IF EXISTS public.catalog_facet_snapshots;
-- +goose StatementEnd
