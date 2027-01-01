-- +goose NO TRANSACTION
-- +goose Up
-- ListProgressPage sorts by whole second, then item ID. The index holds that
-- exact order, so a page is one ordered read however many rows share a second.
-- An index on the plain updated_at would also match other lists: the planner
-- then walked a whole profile newest first to find its few audiobooks.
--
-- An interrupted concurrent build leaves an invalid index, so drop it first.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_uwp_profile_page_order;
CREATE INDEX CONCURRENTLY idx_uwp_profile_page_order
    ON public.user_watch_progress
    (user_id, profile_id, (date_trunc('second', updated_at AT TIME ZONE 'UTC')) DESC, media_item_id DESC);

-- Statistics for an indexed expression exist only after the next sample.
ANALYZE public.user_watch_progress;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_uwp_profile_page_order;
