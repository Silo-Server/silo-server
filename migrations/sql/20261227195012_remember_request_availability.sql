-- +goose Up
ALTER TABLE public.media_requests ADD COLUMN was_available boolean NOT NULL DEFAULT false;

-- A catalog match can predate a failed follower lookup or delivery. Only
-- carry over records gated on presence, never a router's import alone.
UPDATE public.media_requests
SET was_available = true
WHERE status = 'completed' AND outcome = 'active'
  AND id IN (
    SELECT request_id FROM public.media_request_events
    WHERE event_type = 'available_in_library'
    UNION ALL
    SELECT request_id FROM public.media_request_targets
    WHERE status = 'completed' AND external_status = 'presence_confirmed'
    UNION ALL
    SELECT reason_flags->>'request_id' FROM public.notification_deliveries
    WHERE type = 'request.fulfilled'
  );

-- +goose Down
ALTER TABLE public.media_requests DROP COLUMN was_available;
