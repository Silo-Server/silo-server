-- +goose Up
-- One "Add a Mac" from Admin: a single-use pairing a Mac redeems for a node
-- key (docs/architecture/transcode-nodes.md, "Pairing a Mac"). The secret is
-- stored only as its SHA-256. The row stays after confirmation as the record
-- of how the node was added; the sweep deletes unconfirmed ones and their
-- placeholder nodes once they expire.
CREATE TABLE public.node_pairings (
    id              text PRIMARY KEY,
    secret_hash     bytea NOT NULL,
    core_url        text NOT NULL,
    spki_sha256     text,
    address_mode    text NOT NULL CHECK (address_mode IN ('automatic', 'pinned')),
    pinned_url      text,
    name            text NOT NULL,
    node_group      text,
    max_jobs        integer,
    binary_sha256   text NOT NULL,
    created_by      integer REFERENCES public.users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    bad_attempts    integer NOT NULL DEFAULT 0,
    revoked_at      timestamptz,
    install_id      text,
    node_id         integer REFERENCES public.stream_nodes (id) ON DELETE SET NULL,
    redeemed_at     timestamptz,
    confirmed_at    timestamptz,
    failure         text,
    CHECK ((address_mode = 'pinned') = (pinned_url IS NOT NULL))
);

CREATE INDEX node_pairings_node_id_idx ON public.node_pairings (node_id) WHERE node_id IS NOT NULL;
CREATE INDEX node_pairings_unconfirmed_expiry_idx ON public.node_pairings (expires_at) WHERE confirmed_at IS NULL;

-- How a transcode node's URL is kept: 'pinned' is the URL an administrator or
-- the node's environment set, never changed by the server; 'automatic' is the
-- address a paired Mac reports, which the server checks and follows. The last
-- report and its check are what Admin shows. None of these columns is
-- configuration the pools read, so track_stream_node_configuration leaves
-- them out and writing them moves neither admin_revision nor the pool
-- generation.
ALTER TABLE public.stream_nodes
    ADD COLUMN address_mode text NOT NULL DEFAULT 'pinned'
        CHECK (address_mode IN ('automatic', 'pinned')),
    ADD COLUMN reported_url text,
    ADD COLUMN address_checked_at timestamptz,
    ADD COLUMN address_check_ok boolean;

-- +goose Down
-- Without node_pairings nothing would ever delete the disabled placeholder
-- nodes of unfinished pairings, or their keys: delete them as revoking does.
DELETE FROM public.stream_nodes
WHERE enabled = false
  AND id IN (SELECT node_id FROM public.node_pairings WHERE confirmed_at IS NULL AND node_id IS NOT NULL);

ALTER TABLE public.stream_nodes
    DROP COLUMN IF EXISTS address_check_ok,
    DROP COLUMN IF EXISTS address_checked_at,
    DROP COLUMN IF EXISTS reported_url,
    DROP COLUMN IF EXISTS address_mode;

DROP TABLE IF EXISTS public.node_pairings;
