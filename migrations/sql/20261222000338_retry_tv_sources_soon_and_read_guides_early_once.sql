-- +goose Up
-- The two tasks that refresh TV sources look every minute now, so that a
-- source that failed is tried again after five minutes. A server saves a
-- task's schedule when it first starts and keeps it from then on. Change
-- only a schedule that is still the one it saved: at startup and every
-- fifteen minutes, and never edited. That save leaves it at revision 2, and
-- each later one raises it, one that puts the same schedule back too.
UPDATE public.task_triggers t SET interval = 60000
WHERE t.task_key IN ('refresh_tv_guide_sources', 'refresh_tv_live_sources') AND t.type = 'interval' AND t.interval = 900000 AND t.max_runtime IS NULL
  AND EXISTS (SELECT 1 FROM public.task_schedules s WHERE s.task_key = t.task_key AND s.revision <= 2)
  AND EXISTS (SELECT 1 FROM public.task_triggers o WHERE o.task_key = t.task_key AND o.type = 'startup' AND o.max_runtime IS NULL)
  AND (SELECT count(*) FROM public.task_triggers o WHERE o.task_key = t.task_key) = 2;

-- listings_until is when a tenth of the channels a guide feeds have run out
-- of listings, as its last applied refresh left them. early_idle_at is when
-- a refresh made early for that last brought nothing later.
ALTER TABLE public.tv_epg_sources
    ADD COLUMN IF NOT EXISTS listings_until timestamptz,
    ADD COLUMN IF NOT EXISTS early_idle_at timestamptz;

-- +goose Down
ALTER TABLE public.tv_epg_sources
    DROP COLUMN IF EXISTS early_idle_at,
    DROP COLUMN IF EXISTS listings_until;
UPDATE public.task_triggers t SET interval = 900000
WHERE t.task_key IN ('refresh_tv_guide_sources', 'refresh_tv_live_sources') AND t.type = 'interval' AND t.interval = 60000 AND t.max_runtime IS NULL
  AND EXISTS (SELECT 1 FROM public.task_schedules s WHERE s.task_key = t.task_key AND s.revision <= 2);
