-- What a person keeps about a book (favorite, watchlist, rating, Not
-- Interested, membership of Silo's collections) belongs to the book, whichever
-- edition they touched. Progress and history stay on the editions. See
-- docs/architecture/book-works.md, "What a person keeps".

-- +goose Up
-- Where the state of an ID went, in the order it moved. A book that took
-- another ID or merged into another leaves its address here, and so does an
-- edition whose item merged into another, for a write that still names the old
-- one. With userdb.backend=sqlite the links of editions are here too: the lists
-- are then in files that this database cannot change, and each file works off
-- the moves after the last one it saw.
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
CREATE INDEX idx_book_state_favorites ON public.user_favorites (media_item_id);
CREATE INDEX idx_book_state_watchlist ON public.user_watchlist (media_item_id);
CREATE INDEX idx_book_state_ratings ON public.user_ratings (media_item_id);
CREATE INDEX idx_book_state_not_interested ON public.user_not_interested (media_item_id);
CREATE INDEX idx_book_state_personal_collection_items ON public.user_personal_collection_items (media_item_id);

-- The item that keeps what a person says about p_id: the book of an edition,
-- else the item itself.
--
-- An ID that the caller still uses but the catalog no longer has is followed
-- to where its book went last, and from there move by move. Whether another book
-- has one of the IDs in between by now does not matter. A live edition ends the
-- walk, since it knows its book.
--
-- With p_after, p_id is an ID that rows were stored under when the move p_after
-- was the last one, and every later move counts, whoever has the ID today.
-- +goose StatementBegin
CREATE FUNCTION public.book_state_item(p_id text, p_after bigint DEFAULT NULL) RETURNS text
    LANGUAGE plpgsql STABLE
AS $$
DECLARE
    item text := p_id;
    seen bigint := p_after;
    step record;
BEGIN
    IF p_after IS NULL AND NOT EXISTS (SELECT 1 FROM public.media_items mi WHERE mi.content_id = p_id) THEN
        SELECT m.id, m.to_id INTO step FROM public.book_state_moves m
        WHERE m.from_id = p_id ORDER BY m.id DESC LIMIT 1;
        IF FOUND THEN
            item := step.to_id;
            seen := step.id;
        END IF;
    END IF;
    WHILE seen IS NOT NULL LOOP
        EXIT WHEN p_after IS NULL AND EXISTS (
            SELECT 1 FROM public.media_items mi WHERE mi.content_id = item AND mi.type IN ('audiobook', 'ebook'));
        SELECT m.id, m.to_id INTO step FROM public.book_state_moves m
        WHERE m.from_id = item AND m.id > seen ORDER BY m.id LIMIT 1;
        EXIT WHEN NOT FOUND;
        item := step.to_id;
        seen := step.id;
    END LOOP;
    RETURN COALESCE((SELECT be.work_content_id FROM public.book_editions be WHERE be.edition_content_id = item), item);
END;
$$;
-- +goose StatementEnd

-- Locks the books and editions among p_ids until the transaction ends, and
-- returns each ID whose state another item keeps, with that item. EnsureWork and
-- an item merge lock the same rows before they move state. So they either wait
-- for this writer and move its rows too, or were first and are seen here. Each
-- query in this function reads a new snapshot, after the locks. A statement that
-- acts on rows the locks protect must therefore run after the one that calls
-- this.
--
-- The order is the one every writer uses: editions by ID, then books by ID. A
-- writer of several entries calls this for all of them before it writes the
-- first; one lock for each row as it comes would deadlock with a merge.
--
-- Movies, series and episodes cost an index probe or two and no lock.
--
-- The plans are fixed because the trigger below calls this for each row, and
-- PostgreSQL would plan every query with an array anew each time.
-- +goose StatementBegin
CREATE FUNCTION public.lock_book_states(p_ids text[]) RETURNS TABLE (id text, state_id text)
    LANGUAGE plpgsql
    SET plan_cache_mode = force_generic_plan
AS $$
#variable_conflict use_column
DECLARE
    named text[] := ARRAY(
        SELECT DISTINCT u.id FROM unnest(p_ids) AS u(id)
        WHERE u.id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM public.media_items mi
                          WHERE mi.content_id = u.id AND mi.type NOT IN ('audiobook', 'ebook', 'book')));
    states text[]; -- in the order of named
    locked text[];
BEGIN
    IF named = '{}' THEN
        RETURN;
    END IF;
    PERFORM 1 FROM public.media_items mi
    WHERE mi.content_id = ANY(named) AND mi.type IN ('audiobook', 'ebook')
    ORDER BY mi.content_id FOR KEY SHARE;
    LOOP
        -- book_state_item, called only for the few IDs that it has to follow.
        states := ARRAY(
            SELECT CASE WHEN mi.content_id IS NULL THEN public.book_state_item(u.id)
                        ELSE COALESCE(be.work_content_id, u.id) END
            FROM unnest(named) WITH ORDINALITY AS u(id, place)
            LEFT JOIN public.media_items mi ON mi.content_id = u.id
            LEFT JOIN public.book_editions be ON be.edition_content_id = u.id
            ORDER BY u.place);
        EXIT WHEN states = locked;
        -- One that is gone when its lock is free leads somewhere else now.
        PERFORM 1 FROM public.media_items mi
        WHERE mi.content_id = ANY(states) AND mi.type IN ('audiobook', 'ebook', 'book')
        ORDER BY mi.content_id FOR KEY SHARE;
        locked := states;
    END LOOP;
    RETURN QUERY
        SELECT u.id, u.state_id FROM unnest(named, states) AS u(id, state_id) WHERE u.state_id <> u.id;
END;
$$;
-- +goose StatementEnd

-- lock_book_states for one item. It returns the item that keeps its state.
-- +goose StatementBegin
CREATE FUNCTION public.lock_book_state(p_id text) RETURNS text
    LANGUAGE plpgsql
AS $$
BEGIN
    RETURN COALESCE((SELECT kept.state_id FROM public.lock_book_states(ARRAY[p_id]) kept), p_id);
END;
$$;
-- +goose StatementEnd

-- Every writer of these tables goes through here: the user store, ratings,
-- imports, a restored profile and server collections. An upsert's conflict check
-- sees the book. A writer of several entries calls lock_book_states first; with
-- the answer it can also drop repeats, because PostgreSQL refuses two editions of
-- one book in a single INSERT ... DO UPDATE.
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
-- playlists. Their members are the editions its clients know, and take no lock.
-- +goose StatementBegin
CREATE FUNCTION public.keep_collection_item_on_book() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.media_items mi
               WHERE mi.content_id = NEW.media_item_id AND mi.type NOT IN ('audiobook', 'ebook', 'book'))
       OR EXISTS (SELECT 1 FROM public.user_personal_collections c
                  WHERE c.user_id = NEW.user_id AND c.id = NEW.collection_id AND NOT c.native) THEN
        RETURN NEW;
    END IF;
    NEW.media_item_id := public.lock_book_state(NEW.media_item_id);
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
DROP FUNCTION IF EXISTS public.lock_book_states(text[]);
DROP FUNCTION IF EXISTS public.book_state_item(text, bigint);
DROP INDEX IF EXISTS public.idx_book_state_personal_collection_items;
DROP INDEX IF EXISTS public.idx_book_state_not_interested;
DROP INDEX IF EXISTS public.idx_book_state_ratings;
DROP INDEX IF EXISTS public.idx_book_state_watchlist;
DROP INDEX IF EXISTS public.idx_book_state_favorites;
DROP TABLE IF EXISTS public.book_state_moves;
