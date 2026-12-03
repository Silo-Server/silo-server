-- +goose Up
-- +goose StatementBegin
-- Audiobookshelf RSS feeds open for a book, a collection or a series, as in
-- Audiobookshelf, and closing a feed removes it, so its slug can be used again.
-- entity_id is the feed's Audiobookshelf entity ID: the book's content ID,
-- the collection ID, or the series ID (the lowercased series name). A book
-- feed keeps library_item_id and a collection feed names its collection row,
-- so deleting either removes the feed. A series has no row of its own; its
-- feed serves nothing once no book names the series.
DELETE FROM abs_rss_feeds WHERE closed_at IS NOT NULL;

ALTER TABLE abs_rss_feeds
    ALTER COLUMN library_item_id DROP NOT NULL,
    ADD COLUMN entity_type text NOT NULL DEFAULT 'libraryItem',
    ADD COLUMN entity_id text,
    ADD COLUMN collection_user_id integer,
    ADD COLUMN collection_id text,
    ADD COLUMN server_address text NOT NULL DEFAULT '',
    ADD COLUMN title text NOT NULL DEFAULT '',
    ADD COLUMN description text,
    ADD COLUMN prevent_indexing boolean NOT NULL DEFAULT true,
    ADD COLUMN owner_name text,
    ADD COLUMN owner_email text,
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

UPDATE abs_rss_feeds f
   SET entity_id = f.library_item_id,
       title = COALESCE(mi.title, '')
  FROM media_items mi
 WHERE mi.content_id = f.library_item_id;

ALTER TABLE abs_rss_feeds
    ALTER COLUMN entity_id SET NOT NULL,
    ALTER COLUMN entity_type DROP DEFAULT,
    ADD CONSTRAINT abs_rss_feeds_collection_fk
        FOREIGN KEY (collection_user_id, collection_id)
        REFERENCES user_personal_collections (user_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT abs_rss_feeds_entity_check CHECK (
        (entity_type = 'libraryItem' AND library_item_id = entity_id AND collection_id IS NULL)
        OR (entity_type = 'collection' AND library_item_id IS NULL AND collection_id = entity_id AND collection_user_id IS NOT NULL)
        OR (entity_type = 'series' AND library_item_id IS NULL AND collection_id IS NULL)
    );

CREATE INDEX abs_rss_feeds_entity_idx ON abs_rss_feeds (entity_type, entity_id);
CREATE INDEX abs_rss_feeds_collection_idx ON abs_rss_feeds (collection_user_id, collection_id)
    WHERE collection_id IS NOT NULL;

-- Audiobookshelf media item shares: a public link (/public/share/{slug}) to
-- one book, opened by an administrator, optionally expiring and optionally
-- downloadable. One share per book, as in Audiobookshelf.
CREATE TABLE abs_media_item_shares (
    id              text PRIMARY KEY,
    slug            text NOT NULL UNIQUE,
    media_item_id   text COLLATE "C" NOT NULL UNIQUE REFERENCES media_items (content_id) ON DELETE CASCADE ON UPDATE CASCADE,
    media_item_type text NOT NULL DEFAULT 'book',
    user_id         integer NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id      uuid,
    is_downloadable boolean NOT NULL DEFAULT false,
    expires_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX abs_media_item_shares_user_idx ON abs_media_item_shares (user_id);

-- A listener's session on a share: the share_session_id cookie names it, and
-- it keeps the listener's position. Audiobookshelf holds these in memory;
-- here any server can serve the next request.
CREATE TABLE abs_media_item_share_sessions (
    id                  text PRIMARY KEY,
    share_id            text NOT NULL REFERENCES abs_media_item_shares (id) ON DELETE CASCADE,
    current_time_seconds double precision NOT NULL DEFAULT 0,
    start_time_seconds  double precision NOT NULL DEFAULT 0,
    duration_seconds    double precision NOT NULL DEFAULT 0,
    ip_address          text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX abs_media_item_share_sessions_share_idx ON abs_media_item_share_sessions (share_id);
CREATE INDEX abs_media_item_share_sessions_updated_idx ON abs_media_item_share_sessions (updated_at);

-- Audiobookshelf e-reader devices a user saved for themself (POST
-- /api/me/ereader-devices), one list per account profile.
CREATE TABLE abs_ereader_devices (
    user_id    integer NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id uuid,
    devices    jsonb NOT NULL DEFAULT '[]'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX abs_ereader_devices_principal_uniq
    ON abs_ereader_devices (user_id, COALESCE(profile_id, '00000000-0000-0000-0000-000000000000'::uuid));
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS abs_ereader_devices;
DROP TABLE IF EXISTS abs_media_item_share_sessions;
DROP TABLE IF EXISTS abs_media_item_shares;
DROP INDEX IF EXISTS abs_rss_feeds_collection_idx;
DROP INDEX IF EXISTS abs_rss_feeds_entity_idx;
DELETE FROM abs_rss_feeds WHERE entity_type <> 'libraryItem';
ALTER TABLE abs_rss_feeds
    DROP CONSTRAINT IF EXISTS abs_rss_feeds_entity_check,
    DROP CONSTRAINT IF EXISTS abs_rss_feeds_collection_fk,
    DROP COLUMN IF EXISTS updated_at,
    DROP COLUMN IF EXISTS owner_email,
    DROP COLUMN IF EXISTS owner_name,
    DROP COLUMN IF EXISTS prevent_indexing,
    DROP COLUMN IF EXISTS description,
    DROP COLUMN IF EXISTS title,
    DROP COLUMN IF EXISTS server_address,
    DROP COLUMN IF EXISTS collection_id,
    DROP COLUMN IF EXISTS collection_user_id,
    DROP COLUMN IF EXISTS entity_id,
    DROP COLUMN IF EXISTS entity_type,
    ALTER COLUMN library_item_id SET NOT NULL;
-- +goose StatementEnd
