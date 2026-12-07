-- +goose Up
-- Server collections allowed live for a limited profile: every movie and series
-- the collection holds is allowed while the collection stays visible. Manual
-- and synced collections read library_collection_items directly; smart server
-- collections read their materialized membership in
-- library_collection_smart_members.
-- +goose StatementBegin
CREATE TABLE public.profile_server_collection_allowances (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    collection_id text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT profile_server_collection_allowances_pkey PRIMARY KEY (user_id, profile_id, collection_id),
    CONSTRAINT profile_server_collection_allowances_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES public.user_profiles(user_id, id) ON DELETE CASCADE,
    CONSTRAINT profile_server_collection_allowances_collection_fkey FOREIGN KEY (collection_id)
        REFERENCES public.library_collections(id) ON DELETE CASCADE
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_profile_server_collection_allowances_collection_id
    ON public.profile_server_collection_allowances (collection_id);
-- +goose StatementEnd

-- Tracks the rule generation for smart server collection allowance
-- materialization. Any update to query_definition or collection_type advances
-- smart_rule_generation in the same UPDATE so readers immediately stop seeing
-- older materialized rows without lock-order conflicts or snapshot races.
-- +goose StatementBegin
ALTER TABLE public.library_collections
    ADD COLUMN smart_rule_generation bigint DEFAULT 0 NOT NULL;
-- +goose StatementEnd

-- Materialized movie and series content IDs for smart server collections that
-- at least one profile allows. Populated when a smart server collection is
-- allowed and refreshed when its rules change, after library scans, and on the
-- periodic smart-collection refresh.
-- +goose StatementBegin
CREATE TABLE public.library_collection_smart_members (
    collection_id text NOT NULL,
    media_item_id text COLLATE "C" NOT NULL,
    rule_generation bigint DEFAULT 0 NOT NULL,
    CONSTRAINT library_collection_smart_members_pkey PRIMARY KEY (collection_id, media_item_id),
    CONSTRAINT library_collection_smart_members_collection_fkey FOREIGN KEY (collection_id)
        REFERENCES public.library_collections(id) ON DELETE CASCADE,
    CONSTRAINT library_collection_smart_members_media_item_fkey FOREIGN KEY (media_item_id)
        REFERENCES public.media_items(content_id) ON UPDATE CASCADE ON DELETE CASCADE
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX idx_library_collection_smart_members_media_item_id
    ON public.library_collection_smart_members (media_item_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.library_collection_smart_members;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS public.profile_server_collection_allowances;
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE public.library_collections
    DROP COLUMN IF EXISTS smart_rule_generation;
-- +goose StatementEnd
