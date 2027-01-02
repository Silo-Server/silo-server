-- +goose Up
ALTER TABLE public.media_requests ADD COLUMN was_available boolean NOT NULL DEFAULT false;
-- A router can also send "presence_confirmed" as its external status.
-- Only Silo's stalled-target check sets this flag.
ALTER TABLE public.media_request_targets ADD COLUMN completed_by_presence boolean NOT NULL DEFAULT false;
-- A router completion that passed the named-season check proves a match,
-- but unlike a stalled target it might own a file at this quality.
ALTER TABLE public.media_request_targets ADD COLUMN seasons_verified boolean NOT NULL DEFAULT false;

-- Before #4183 a late router update could reopen a target and keep its
-- presence_confirmed marker. Even a later completion could then match
-- the old warning. Require creation after the first higher Goose version
-- shipped with the guard. Use database times (see zone allowance below),
-- since the API clock that timestamps warnings can differ.
UPDATE public.media_request_targets t
SET completed_by_presence = true
WHERE t.status = 'completed' AND t.external_status = 'presence_confirmed'
  AND t.created_at >= (
    SELECT (min(tstamp) AT TIME ZONE 'UTC') + interval '16 hours'
    FROM public.goose_db_version
    WHERE version_id = 20261114222928 AND is_applied
  )
  AND EXISTS (
    SELECT 1 FROM public.operational_logs l
    WHERE l.request_id = t.request_id
      AND l.component = 'requests' AND l.level = 'warn'
      AND l.message = 'requests: retired stalled target on presence'
      -- Ignore remote logs (nodecontrol.LogNodeID appends #id).
      AND l.node_id <> '' AND l.node_id !~ '#[0-9]+$'
      AND l.attrs @> jsonb_build_object('target_id', t.id, 'quality', t.quality)
  );

-- #3676 required a library check for named seasons. The next commit added
-- this Goose version. Its installation time has no zone. Allow 16 hours
-- west of UTC so a restore in another zone cannot move the cutoff earlier.
-- Keep the proof on the target even if another quality failed. A retry
-- can later complete the request simply by dropping that quality.
UPDATE public.media_request_targets t
SET seasons_verified = true
FROM public.media_requests r
WHERE r.id = t.request_id
  AND r.media_type = 'series' AND cardinality(r.seasons) > 0
  AND t.status = 'completed'
  AND t.updated_at >= (
    SELECT (min(tstamp) AT TIME ZONE 'UTC') + interval '16 hours'
    FROM public.goose_db_version
    WHERE version_id = 20261109104259 AND is_applied
  );

UPDATE public.media_requests
SET was_available = true
WHERE status = 'completed' AND outcome = 'active'
  AND id IN (
    SELECT request_id FROM public.media_request_events
    WHERE event_type = 'available_in_library'
    UNION ALL
    SELECT request_id FROM public.media_request_targets WHERE seasons_verified OR completed_by_presence
    UNION ALL
    SELECT reason_flags->>'request_id' FROM public.notification_deliveries
    WHERE type = 'request.fulfilled'
  );

-- +goose Down
ALTER TABLE public.media_request_targets DROP COLUMN seasons_verified;
ALTER TABLE public.media_request_targets DROP COLUMN completed_by_presence;
ALTER TABLE public.media_requests DROP COLUMN was_available;
