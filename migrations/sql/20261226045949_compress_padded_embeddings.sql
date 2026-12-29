-- +goose Up
-- pgvector defaults to EXTERNAL, so even a long run of zeroes goes to
-- disk in full. Allow TOAST compression without rewriting existing rows
-- or requiring a particular compression library on a restore target.
--
-- ALTER needs a short exclusive lock, and new readers queue behind a
-- session waiting for one. Wait at most 2 seconds at a time, then pause so
-- they can run. Each wait must outlast deadlock_timeout (1 second by
-- default): PostgreSQL cancels a regular autovacuum only for a session that
-- has waited that long, so NOWAIT would never get past one.
-- +goose StatementBegin
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    SET LOCAL lock_timeout = '2s';
    LOOP
        BEGIN
            LOCK TABLE ONLY public.media_item_embeddings IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(1);
        END;
    END LOOP;
    ALTER TABLE public.media_item_embeddings ALTER COLUMN embedding SET STORAGE EXTENDED;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Takes the lock the same way as Up.
-- +goose StatementBegin
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    SET LOCAL lock_timeout = '2s';
    LOOP
        BEGIN
            LOCK TABLE ONLY public.media_item_embeddings IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(1);
        END;
    END LOOP;
    ALTER TABLE public.media_item_embeddings ALTER COLUMN embedding SET STORAGE EXTERNAL;
END $$;
-- +goose StatementEnd
