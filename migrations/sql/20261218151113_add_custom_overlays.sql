-- +goose Up
-- +goose StatementBegin
-- Server-defined custom card overlays. Each overlay resolves membership from
-- one of two sources:
--   - items:      explicit item assignments pushed via the admin API (Kometa, scripts)
--   - collection: stored members of an existing non-smart library_collection (read live)
CREATE TABLE public.custom_overlays (
    id               bigserial   PRIMARY KEY,
    slug             text        NOT NULL UNIQUE
                                 CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,47}$'),
    name             text        NOT NULL
                                 CHECK (btrim(name) <> '' AND char_length(name) <= 64),
    description      text        NOT NULL DEFAULT ''
                                 CHECK (char_length(description) <= 200),
    label            text        NOT NULL DEFAULT ''
                                 CHECK (char_length(label) <= 32),
    source           text        NOT NULL
                                 CHECK (source IN ('items', 'collection')),
    collection_id    text        NULL REFERENCES public.library_collections(id) ON DELETE SET NULL,
    label_mode       text        NOT NULL DEFAULT 'static'
                                 CHECK (label_mode IN ('static', 'rank')),
    default_enabled  boolean     NOT NULL DEFAULT true,
    default_position text        NOT NULL DEFAULT 'top-left'
                                 CHECK (default_position IN ('top-left', 'bottom-left', 'bottom-right', 'left-edge', 'right-edge')),
    default_accent   text        NULL
                                 CHECK (default_accent IS NULL OR default_accent ~ '^#[0-9a-fA-F]{6}$'),
    image            text        NULL
                                 CHECK (image IS NULL OR image ~ '^[0-9a-f]{64}\.webp$'),
    value_images     jsonb       NOT NULL DEFAULT '{}'::jsonb
                                 CHECK (jsonb_typeof(value_images) = 'object'),
    managed_by       text        NOT NULL DEFAULT ''
                                 CHECK (char_length(managed_by) <= 64),
    sort_order       integer     NOT NULL DEFAULT 0,
    revision         bigint      NOT NULL DEFAULT 1,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_custom_overlays_collection_id
    ON public.custom_overlays (collection_id)
    WHERE collection_id IS NOT NULL;

CREATE FUNCTION public.bump_custom_overlay_revision_on_collection_clear()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.collection_id IS NOT NULL AND NEW.collection_id IS NULL AND NEW.revision = OLD.revision THEN
        NEW.revision := OLD.revision + 1;
        NEW.updated_at := now();
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_custom_overlays_collection_clear_revision
    BEFORE UPDATE OF collection_id ON public.custom_overlays
    FOR EACH ROW
    EXECUTE FUNCTION public.bump_custom_overlay_revision_on_collection_clear();

-- Explicit per-item custom overlay assignments for source='items'. Primary key
-- leads with content_id for hot-path card page reads and media_items ON DELETE
-- CASCADE; the secondary index serves sync diffs, paginated admin listings, and
-- custom_overlays ON DELETE CASCADE.
CREATE TABLE public.custom_overlay_items (
    content_id text COLLATE "C" NOT NULL REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE,
    overlay_id bigint           NOT NULL REFERENCES public.custom_overlays(id) ON DELETE CASCADE,
    value      text             NULL CHECK (value IS NULL OR (btrim(value) <> '' AND char_length(value) <= 32)),
    rank       integer          NULL CHECK (rank IS NULL OR rank > 0),
    PRIMARY KEY (content_id, overlay_id)
);

CREATE INDEX idx_custom_overlay_items_overlay_content
    ON public.custom_overlay_items (overlay_id, content_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.custom_overlay_items;
DROP TRIGGER IF EXISTS trg_custom_overlays_collection_clear_revision ON public.custom_overlays;
DROP TABLE IF EXISTS public.custom_overlays;
DROP FUNCTION IF EXISTS public.bump_custom_overlay_revision_on_collection_clear();
-- +goose StatementEnd
