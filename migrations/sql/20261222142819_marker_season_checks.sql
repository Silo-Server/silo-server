-- +goose Up
-- Seasons in which the scheduled marker run last found nothing to do. The run
-- skips such a season, without reading its files, until something it read
-- changes. Rows are only a shortcut: with none, the run checks every season.
CREATE TABLE public.marker_season_checks (
    season_id text COLLATE "C" NOT NULL REFERENCES public.seasons (content_id) ON DELETE CASCADE ON UPDATE CASCADE,
    -- The marker kinds and passes the run covered. Servers with different
    -- ffmpeg builds cover different ones, and each keeps its own row.
    scope text NOT NULL,
    -- The server build and detection settings that decided.
    rules text NOT NULL,
    -- Digest of the versions of the file and season state rows it read.
    inputs bytea NOT NULL,
    -- The transaction that wrote the row, which holds only while it is also
    -- the row's xmin. A row copied or restored from elsewhere has another, and
    -- the row versions behind its inputs mean nothing here.
    written_by xid NOT NULL,
    intro_groups integer NOT NULL,
    credits_groups integer NOT NULL,
    -- When a group whose analysis was only partial is due again.
    recheck_at timestamptz,
    PRIMARY KEY (season_id, scope)
);

-- +goose Down
DROP TABLE public.marker_season_checks;
