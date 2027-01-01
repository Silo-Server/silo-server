-- +goose Up
-- One transcript per media file and language, derived from the
-- file's subtitles and rebuilt on demand. status, the lease columns and
-- retry_after let every node share one build per key and one backoff.
-- payload_version is the PayloadVersion of the server that claimed the row: a
-- server rebuilds older rows and never takes a newer one.
CREATE TABLE public.dialogue_transcripts (
    media_file_id    integer     NOT NULL REFERENCES public.media_files (id) ON DELETE CASCADE,
    language         text        NOT NULL,
    status           text        NOT NULL CHECK (status IN ('building', 'complete', 'failed')),
    payload_version  integer     NOT NULL CHECK (payload_version > 0),
    file_hash        text        NOT NULL,
    file_size        bigint      NOT NULL,
    duration_seconds integer     NOT NULL,
    source           jsonb       NOT NULL,
    cue_count        integer,
    payload          bytea,
    failure_count    integer     NOT NULL DEFAULT 0,
    last_error       text,
    retry_after      timestamptz,
    claimed_by       text,
    claim_expires_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (media_file_id, language),
    CHECK (status <> 'complete' OR (payload IS NOT NULL AND cue_count IS NOT NULL))
);

ALTER TABLE public.media_folders
    ADD COLUMN dialogue_processing_enabled boolean NOT NULL DEFAULT false;

-- One digest per media file and recap language: the events one AI call found
-- in that file's dialogue. Claimed under the key, fingerprinted once the
-- transcript settles. Derived; left out of backups.
CREATE TABLE public.dialogue_digests (
    media_file_id    integer     NOT NULL REFERENCES public.media_files (id) ON DELETE CASCADE,
    language         text        NOT NULL,
    status           text        NOT NULL CHECK (status IN ('writing', 'complete', 'failed')),
    fingerprint      text,
    events           jsonb,
    model            text,
    failure_count    integer     NOT NULL DEFAULT 0,
    last_error       text,
    retry_after      timestamptz,
    claimed_by       text,
    claim_expires_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (media_file_id, language),
    CHECK (status <> 'complete' OR (events IS NOT NULL AND fingerprint IS NOT NULL))
);

-- One recap per kind, typed anchor, language and source set. The intent key
-- exists before any transcript; the fingerprint is written when inputs settle.
-- revision counts completed writes of the row; a translation names the
-- revision it translated.
CREATE TABLE public.dialogue_recaps (
    id               bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    kind             text        NOT NULL CHECK (kind IN ('previously', 'last_season', 'so_far')),
    episode_id       text        COLLATE "C" REFERENCES public.episodes (content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    season_id        text        COLLATE "C" REFERENCES public.seasons (content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    media_file_id    integer     REFERENCES public.media_files (id) ON DELETE CASCADE,
    point_seconds    integer,
    language         text        NOT NULL,
    source_key       text        NOT NULL,
    status           text        NOT NULL CHECK (status IN ('writing', 'complete', 'failed')),
    fingerprint      text,
    revision         bigint      NOT NULL DEFAULT 0,
    bullets          jsonb,
    model            text,
    failure_count    integer     NOT NULL DEFAULT 0,
    last_error       text,
    retry_after      timestamptz,
    claimed_by       text,
    claim_expires_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    CHECK (
        (kind = 'previously'  AND episode_id IS NOT NULL AND season_id IS NULL AND media_file_id IS NULL AND point_seconds IS NULL) OR
        (kind = 'last_season' AND season_id IS NOT NULL AND episode_id IS NULL AND media_file_id IS NULL AND point_seconds IS NULL) OR
        (kind = 'so_far'      AND media_file_id IS NOT NULL AND point_seconds IS NOT NULL AND point_seconds >= 0
                              AND point_seconds % 30 = 0 AND episode_id IS NULL AND season_id IS NULL)
    ),
    CHECK (status <> 'complete' OR (bullets IS NOT NULL AND fingerprint IS NOT NULL AND revision > 0))
);
-- Each kind has its own anchor column, so an anchor that is set names the kind.
-- The predicates say NOT NULL and not the kind because a cascade looks rows up
-- by the anchor alone, and could not use an index limited to a kind.
CREATE UNIQUE INDEX dialogue_recaps_previously_key  ON public.dialogue_recaps (episode_id, language, source_key) WHERE episode_id IS NOT NULL;
CREATE UNIQUE INDEX dialogue_recaps_last_season_key ON public.dialogue_recaps (season_id, language, source_key) WHERE season_id IS NOT NULL;
CREATE UNIQUE INDEX dialogue_recaps_so_far_key      ON public.dialogue_recaps (media_file_id, language, source_key, point_seconds) WHERE media_file_id IS NOT NULL;

-- One translation per recap and app language. recap_revision is the recap's
-- revision when translated; any later write of the recap makes it stale.
CREATE TABLE public.dialogue_recap_translations (
    recap_id         bigint      NOT NULL REFERENCES public.dialogue_recaps (id) ON DELETE CASCADE,
    language         text        NOT NULL,
    recap_revision   bigint      NOT NULL,
    status           text        NOT NULL CHECK (status IN ('writing', 'complete', 'failed')),
    bullets          jsonb,
    model            text,
    failure_count    integer     NOT NULL DEFAULT 0,
    last_error       text,
    retry_after      timestamptz,
    claimed_by       text,
    claim_expires_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (recap_id, language),
    CHECK (status <> 'complete' OR bullets IS NOT NULL)
);

-- One translation per digest and app language, written when a viewer opens the
-- episode. fingerprint is the digest's when translated; a digest written again
-- makes it stale.
CREATE TABLE public.dialogue_digest_translations (
    media_file_id    integer     NOT NULL,
    language         text        NOT NULL,
    target           text        NOT NULL,
    fingerprint      text        NOT NULL,
    status           text        NOT NULL CHECK (status IN ('writing', 'complete', 'failed')),
    events           jsonb,
    model            text,
    failure_count    integer     NOT NULL DEFAULT 0,
    last_error       text,
    retry_after      timestamptz,
    claimed_by       text,
    claim_expires_at timestamptz,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (media_file_id, language, target),
    FOREIGN KEY (media_file_id, language) REFERENCES public.dialogue_digests (media_file_id, language) ON DELETE CASCADE,
    CHECK (status <> 'complete' OR events IS NOT NULL)
);

-- +goose Down
DROP TABLE IF EXISTS public.dialogue_digest_translations;
DROP TABLE IF EXISTS public.dialogue_recap_translations;
DROP TABLE IF EXISTS public.dialogue_recaps;
DROP TABLE IF EXISTS public.dialogue_digests;
ALTER TABLE public.media_folders DROP COLUMN IF EXISTS dialogue_processing_enabled;
DROP TABLE IF EXISTS public.dialogue_transcripts;
