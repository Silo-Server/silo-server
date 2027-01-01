-- +goose Up
-- Even ON ONLY takes a SHARE lock. Wait between attempts without
-- queuing new log writers behind the migration.
-- +goose StatementBegin
DO $$
BEGIN
    LOOP
        BEGIN
            LOCK TABLE ONLY public.operational_logs IN SHARE MODE NOWAIT;
            EXIT;
        EXCEPTION WHEN lock_not_available THEN
            PERFORM pg_sleep(0.05);
        END;
    END LOOP;
END $$;
-- +goose StatementEnd

-- Only create the parents here. Operational log cleanup builds the leaf
-- indexes concurrently and attaches them before retiring each full index.
-- Inserts normally arrive in time order. Fill the right edge of the tree
-- and scan it backward for the newest rows, including ties.
CREATE INDEX operational_logs_time_idx ON ONLY public.operational_logs ("timestamp", id);

-- Keep time order within each ID. Writers store missing IDs as NULL, so
-- even older readers that use WHERE session_id = $1 can use a partial index under
-- a generic plan. Older empty strings age out with their partitions.
CREATE INDEX operational_logs_request_idx ON ONLY public.operational_logs (request_id, "timestamp" DESC) WHERE request_id IS NOT NULL;
CREATE INDEX operational_logs_session_idx ON ONLY public.operational_logs (session_id, "timestamp" DESC) WHERE session_id IS NOT NULL;
CREATE INDEX operational_logs_playback_session_idx ON ONLY public.operational_logs (playback_session_id, "timestamp" DESC) WHERE playback_session_id IS NOT NULL;
CREATE INDEX operational_logs_user_idx ON ONLY public.operational_logs (user_id, "timestamp" DESC) WHERE user_id IS NOT NULL;

-- +goose Down
-- Hold the same locks as partman until commit. Otherwise a builder could
-- leave a standalone leaf after the sweep below. Never wait here with a
-- snapshot that a concurrent build needs to finish.
-- +goose StatementBegin
DO $$
DECLARE
    idx text;
BEGIN
    FOREACH idx IN ARRAY ARRAY['operational_logs_time_idx', 'operational_logs_request_idx',
            'operational_logs_session_idx', 'operational_logs_playback_session_idx', 'operational_logs_user_idx']
    LOOP
        IF NOT pg_try_advisory_xact_lock(hashtextextended('silo:partition-index:public:' || idx, 0)) THEN
            RAISE EXCEPTION 'Index % is being built. Retry rollback after cleanup.', idx USING ERRCODE = '55P03';
        END IF;
    END LOOP;
END $$;
-- +goose StatementEnd

-- Cleanup may have retired any subset of the original indexes.
CREATE INDEX IF NOT EXISTS idx_operational_logs_timestamp_id ON public.operational_logs ("timestamp" DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_operational_logs_request_id ON public.operational_logs (request_id, "timestamp" DESC);
CREATE INDEX IF NOT EXISTS idx_operational_logs_session_id ON public.operational_logs (session_id, "timestamp" DESC);
CREATE INDEX IF NOT EXISTS idx_operational_logs_playback_session_id ON public.operational_logs (playback_session_id, "timestamp" DESC);
CREATE INDEX IF NOT EXISTS idx_operational_logs_user_id ON public.operational_logs (user_id, "timestamp" DESC);
DROP INDEX public.operational_logs_user_idx;
DROP INDEX public.operational_logs_playback_session_idx;
DROP INDEX public.operational_logs_session_idx;
DROP INDEX public.operational_logs_request_idx;
DROP INDEX public.operational_logs_time_idx;

-- Cancellation during a concurrent build or just before ATTACH can leave
-- a standalone index. Only remove partman's names for these exact leaves.
-- +goose StatementBegin
DO $$
DECLARE
    leftover regclass;
BEGIN
    FOR leftover IN
        SELECT i.indexrelid
        FROM pg_inherits p
        JOIN pg_index i ON i.indrelid = p.inhrelid
        JOIN pg_class c ON c.oid = i.indexrelid
        WHERE p.inhparent = 'public.operational_logs'::regclass
          AND NOT c.relispartition
          AND c.relname ~ ('^operational_logs_(time|request|session|playback_session|user)_idx_p_' || p.inhrelid || '$')
    LOOP
        EXECUTE 'DROP INDEX ' || leftover;
    END LOOP;
END $$;
-- +goose StatementEnd
