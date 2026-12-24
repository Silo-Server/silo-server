-- What a person keeps about a book (favorite, watchlist, rating, Not
-- Interested, membership of Silo's collections) belongs to the book, whichever
-- edition they touched. Progress and history stay on the editions. See
-- docs/architecture/book-works.md, "What a person keeps".

-- +goose Up
-- Where the state of an ID went, in the order it moved. A book that took
-- another ID or merged into another leaves its address here, for a write that
-- still names the old one. With userdb.backend=sqlite the links of editions are
-- here too: the lists are then in files that this database cannot change, and
-- each file works off the moves after the last one it saw.
--
-- The columns are not named like content ID references, because
-- silo_rename_content_ids rewrites those and would rewrite the past.
CREATE TABLE public.book_state_moves (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    from_id text COLLATE "C" NOT NULL,
    -- The same as from_id when a new book took that ID over.
    to_id text COLLATE "C" NOT NULL,
    moved_at timestamp with time zone NOT NULL DEFAULT now()
);

CREATE INDEX idx_book_state_moves_from ON public.book_state_moves (from_id, id);

-- Linking an edition looks for its state in each of these by item alone.
-- library_collection_items has such an index.
CREATE INDEX idx_user_favorites_item ON public.user_favorites (media_item_id);
CREATE INDEX idx_user_watchlist_item ON public.user_watchlist (media_item_id);
CREATE INDEX idx_user_ratings_item ON public.user_ratings (media_item_id);
CREATE INDEX idx_user_not_interested_item ON public.user_not_interested (media_item_id);
CREATE INDEX idx_user_personal_collection_items_item ON public.user_personal_collection_items (media_item_id);

-- The item that keeps what a person says about p_id: the book of an edition,
-- else the item itself. It locks a book or an edition until the transaction
-- ends, so EnsureWork, which locks the same rows before it moves their state,
-- either waits for this write and moves it too, or was first and is seen here.
-- Each query in this function reads a new snapshot, after the lock. A statement
-- that acts on rows the lock protects must therefore run after the one that
-- calls this.
--
-- Movies, series and episodes cost one or two index probes and no lock.
-- +goose StatementBegin
CREATE FUNCTION public.lock_book_state(p_id text) RETURNS text
    LANGUAGE plpgsql
AS $$
DECLARE
    item text := p_id;
    kind text;
    target text;
BEGIN
    -- The bound only guards against addresses that point at each other.
    FOR hop IN 1..32 LOOP
        SELECT mi.type INTO kind FROM public.media_items mi WHERE mi.content_id = item;
        IF FOUND THEN
            IF kind NOT IN ('audiobook', 'ebook', 'book') THEN
                RETURN item;
            END IF;
            PERFORM 1 FROM public.media_items mi WHERE mi.content_id = item FOR KEY SHARE;
            IF FOUND THEN
                SELECT be.work_content_id INTO target FROM public.book_editions be WHERE be.edition_content_id = item;
                RETURN COALESCE(target, item);
            END IF;
        END IF;
        -- Not in the catalog, or gone while this waited for the lock.
        SELECT m.to_id INTO target FROM public.book_state_moves m WHERE m.from_id = item ORDER BY m.id DESC LIMIT 1;
        IF NOT FOUND OR target = item THEN
            RETURN item;
        END IF;
        item := target;
    END LOOP;
    RETURN item;
END;
$$;
-- +goose StatementEnd

-- Every writer of these tables goes through here: the user store, ratings,
-- imports, a restored profile and server collections. An upsert's conflict check
-- sees the book. Two editions of one book in a single INSERT ... DO UPDATE are
-- refused by PostgreSQL, so such a caller maps and deduplicates first.
-- +goose StatementBegin
CREATE FUNCTION public.keep_state_on_book() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    -- The usual case, without the cost of another function call.
    IF EXISTS (SELECT 1 FROM public.media_items mi
               WHERE mi.content_id = NEW.media_item_id AND mi.type NOT IN ('audiobook', 'ebook', 'book')) THEN
        RETURN NEW;
    END IF;
    NEW.media_item_id := public.lock_book_state(NEW.media_item_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- Collections that are not native are Audiobookshelf's collections and
-- playlists. Their members are the editions its clients know.
-- +goose StatementBegin
CREATE FUNCTION public.keep_collection_item_on_book() RETURNS trigger
    LANGUAGE plpgsql
AS $$
DECLARE
    target text;
BEGIN
    IF EXISTS (SELECT 1 FROM public.media_items mi
               WHERE mi.content_id = NEW.media_item_id AND mi.type NOT IN ('audiobook', 'ebook', 'book')) THEN
        RETURN NEW;
    END IF;
    target := public.lock_book_state(NEW.media_item_id);
    IF target <> NEW.media_item_id AND NOT EXISTS (
        SELECT 1 FROM public.user_personal_collections c
        WHERE c.user_id = NEW.user_id AND c.id = NEW.collection_id AND NOT c.native
    ) THEN
        NEW.media_item_id := target;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.user_favorites
    FOR EACH ROW EXECUTE FUNCTION public.keep_state_on_book();
CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.user_watchlist
    FOR EACH ROW EXECUTE FUNCTION public.keep_state_on_book();
CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.user_ratings
    FOR EACH ROW EXECUTE FUNCTION public.keep_state_on_book();
CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.user_not_interested
    FOR EACH ROW EXECUTE FUNCTION public.keep_state_on_book();
CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.library_collection_items
    FOR EACH ROW EXECUTE FUNCTION public.keep_state_on_book();
CREATE TRIGGER trg_keep_state_on_book BEFORE INSERT ON public.user_personal_collection_items
    FOR EACH ROW EXECUTE FUNCTION public.keep_collection_item_on_book();

-- +goose Down
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.user_personal_collection_items;
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.library_collection_items;
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.user_not_interested;
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.user_ratings;
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.user_watchlist;
DROP TRIGGER IF EXISTS trg_keep_state_on_book ON public.user_favorites;
DROP FUNCTION IF EXISTS public.keep_collection_item_on_book();
DROP FUNCTION IF EXISTS public.keep_state_on_book();
DROP FUNCTION IF EXISTS public.lock_book_state(text);
DROP INDEX IF EXISTS public.idx_user_personal_collection_items_item;
DROP INDEX IF EXISTS public.idx_user_not_interested_item;
DROP INDEX IF EXISTS public.idx_user_ratings_item;
DROP INDEX IF EXISTS public.idx_user_watchlist_item;
DROP INDEX IF EXISTS public.idx_user_favorites_item;
DROP TABLE IF EXISTS public.book_state_moves;
