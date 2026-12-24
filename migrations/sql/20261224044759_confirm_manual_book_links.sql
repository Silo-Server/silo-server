-- +goose Up
-- Before books had an item of their own, an admin could link an audiobook and an
-- ebook by hand (literary_work_items). Each such link becomes a confirmed match,
-- which bookworks takes as the admin's word. Links that Silo made itself carry
-- nothing over: the new rules decide. This runs once for each database, so also
-- for one restored from an older backup, and never brings back a link that an
-- admin undid later.

-- Unlinking an item left its confirmed match behind. The unlinking came last.
DELETE FROM public.literary_work_match_decisions d
WHERE d.decision = 'confirmed'
  AND NOT EXISTS (
      SELECT 1 FROM public.literary_work_items a
      JOIN public.literary_work_items b ON b.work_id = a.work_id
      WHERE a.content_id = d.source_content_id AND b.content_id = d.target_content_id
  );

-- Each item linked by hand to a work is confirmed with the oldest item that
-- Silo had put there itself, so that it stays with the book it was added to, and
-- with the first of the others linked by hand. Whether the automatic ones are
-- the same book is not for the admin's link to say. A pair that has a decision
-- keeps it.
WITH ranked AS (
    SELECT content_id, link_source = 'manual' AS by_hand,
           first_value(content_id) OVER (PARTITION BY work_id, link_source = 'manual' ORDER BY created_at, content_id) AS first_alike,
           first_value(content_id) OVER (PARTITION BY work_id ORDER BY link_source = 'manual', created_at, content_id) AS first_id
    FROM public.literary_work_items
    WHERE format_type IN ('audiobook', 'ebook')
)
INSERT INTO public.literary_work_match_decisions (source_content_id, target_content_id, decision)
SELECT DISTINCT other.first_id, ranked.content_id, 'confirmed'
FROM ranked CROSS JOIN LATERAL (VALUES (ranked.first_id), (ranked.first_alike)) AS other(first_id)
WHERE by_hand AND other.first_id <> ranked.content_id
  AND NOT EXISTS (
      SELECT 1 FROM public.literary_work_match_decisions d
      WHERE (d.source_content_id, d.target_content_id) IN ((other.first_id, ranked.content_id), (ranked.content_id, other.first_id))
  );

-- +goose Down
-- A confirmed match does not say where it came from, so they stay.
SELECT 1;
