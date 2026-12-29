-- +goose Up
-- On Now rows on Home (contract amendment 20): rows of what live TV has on
-- now, kept apart from the page's sections. A row is the administrator's,
-- shown to every profile (user_id and profile_id null), or one a profile
-- added. It stands right after one of the profile's Home sections
-- (after_section, a section id as the section routes name it) or, with none,
-- at the top; rows after the same section are in sort_order. Its channels
-- are a source: the profile's favorites, a TV collection or a group as
-- viewers see it. There is no foreign key to tv_collections or to the
-- sections: a row whose collection or section is gone is kept, and read as
-- what is left of it.
CREATE TABLE IF NOT EXISTS public.tv_home_rows (
    id text PRIMARY KEY,
    user_id integer,
    profile_id text,
    title text NOT NULL DEFAULT '' CHECK (char_length(title) <= 200),
    source text NOT NULL CHECK (source IN ('favorites', 'collection', 'group')),
    collection_id text NOT NULL DEFAULT '' CHECK (octet_length(collection_id) <= 64),
    group_name text NOT NULL DEFAULT '' CHECK (char_length(group_name) <= 200),
    item_limit integer NOT NULL DEFAULT 20 CHECK (item_limit BETWEEN 1 AND 50),
    after_section text CHECK (after_section IS NULL OR char_length(after_section) BETWEEN 1 AND 128),
    sort_order integer NOT NULL DEFAULT 0,
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tv_home_rows_owner_check CHECK ((user_id IS NULL) = (profile_id IS NULL)),
    CONSTRAINT tv_home_rows_source_fields_check CHECK (
        (source = 'collection') = (collection_id <> '')
        AND (source = 'group') = (group_name <> '')),
    CONSTRAINT tv_home_rows_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES public.user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS tv_home_rows_profile_idx ON public.tv_home_rows (user_id, profile_id);

-- A profile's choices about the administrator's rows: hidden, or placed
-- after another section (placed, with after_section null for the top).
-- A row the profile has made no choice about stands where the
-- administrator put it.
CREATE TABLE IF NOT EXISTS public.tv_home_row_choices (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    row_id text NOT NULL REFERENCES public.tv_home_rows (id) ON DELETE CASCADE,
    hidden boolean NOT NULL DEFAULT false,
    placed boolean NOT NULL DEFAULT false,
    after_section text CHECK (after_section IS NULL OR char_length(after_section) BETWEEN 1 AND 128),
    sort_order integer NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id, row_id),
    CONSTRAINT tv_home_row_choices_profile_fkey FOREIGN KEY (user_id, profile_id)
        REFERENCES public.user_profiles (user_id, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS tv_home_row_choices_row_idx ON public.tv_home_row_choices (row_id);

-- +goose Down
DROP TABLE IF EXISTS public.tv_home_row_choices;
DROP TABLE IF EXISTS public.tv_home_rows;
