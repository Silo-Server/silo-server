-- +goose Up
ALTER TABLE public.media_requests ADD COLUMN was_available boolean NOT NULL DEFAULT false;
-- A router can also send "presence_confirmed" as its external status.
-- Only Silo's stalled-target check sets this flag, starting with this release.
ALTER TABLE public.media_request_targets ADD COLUMN completed_by_presence boolean NOT NULL DEFAULT false;

UPDATE public.media_requests
SET was_available = true
WHERE status = 'completed' AND outcome = 'active'
  AND id IN (
    SELECT request_id FROM public.media_request_events
    WHERE event_type = 'available_in_library'
    UNION ALL
    -- #3676 required a library check for named seasons. The very next
    -- commit added this Goose version. Use its local install time so
    -- upgrades from older, router-only builds cannot invent a match.
    SELECT t.request_id
    FROM public.media_request_targets t
    JOIN public.media_requests r ON r.id = t.request_id
    WHERE r.media_type = 'series' AND cardinality(r.seasons) > 0
      AND t.status = 'completed'
      AND t.updated_at >= (
        SELECT min(tstamp)::timestamptz FROM public.goose_db_version
        WHERE version_id = 20261109104259 AND is_applied
      )
    UNION ALL
    SELECT reason_flags->>'request_id' FROM public.notification_deliveries
    WHERE type = 'request.fulfilled'
  );

-- +goose Down
ALTER TABLE public.media_request_targets DROP COLUMN completed_by_presence;
ALTER TABLE public.media_requests DROP COLUMN was_available;
