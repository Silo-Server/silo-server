-- +goose Up
-- pgvector defaults to EXTERNAL, so even a long run of zeroes goes to
-- disk in full. Allow TOAST compression without rewriting existing rows
-- or requiring a particular compression library on a restore target.
-- ALTER needs a short exclusive lock. Don't queue readers or writers
-- behind it while a recommendation query finishes.
-- +goose StatementBegin
DO $$
DECLARE
    deadline timestamptz := clock_timestamp() + interval '30 seconds';
BEGIN
    LOOP
        BEGIN
            LOCK TABLE ONLY public.media_item_embeddings IN ACCESS EXCLUSIVE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            IF clock_timestamp() >= deadline THEN
                RAISE;
            END IF;
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
    ALTER TABLE public.media_item_embeddings ALTER COLUMN embedding SET STORAGE EXTENDED;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Retry rollback after a busy reader finishes.
LOCK TABLE ONLY public.media_item_embeddings IN ACCESS EXCLUSIVE MODE NOWAIT;
ALTER TABLE public.media_item_embeddings ALTER COLUMN embedding SET STORAGE EXTERNAL;
