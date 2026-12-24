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

-- The items linked by hand to one work are each confirmed with the first of
-- them. One that was added to a work of automatic links is confirmed with the
-- oldest item there only: whether the others are the same book is not for the
-- admin's link to say. A pair that has a decision keeps it.
WITH ranked AS (
    SELECT content_id, link_source = 'manual' AS by_hand,
           first_value(content_id) OVER members AS first_id,
           row_number() OVER members AS place,
           count(*) FILTER (WHERE link_source = 'manual') OVER (PARTITION BY work_id) AS manual_links
    FROM public.literary_work_items
    WHERE format_type IN ('audiobook', 'ebook')
    WINDOW members AS (PARTITION BY work_id ORDER BY link_source = 'manual' DESC, created_at, content_id)
)
INSERT INTO public.literary_work_match_decisions (source_content_id, target_content_id, decision)
SELECT first_id, content_id, 'confirmed'
FROM ranked
WHERE place > 1
  AND (by_hand OR (manual_links = 1 AND place = 2))
  AND NOT EXISTS (
      SELECT 1 FROM public.literary_work_match_decisions d
      WHERE (d.source_content_id, d.target_content_id) IN ((first_id, content_id), (content_id, first_id))
  );

-- +goose Down
-- A confirmed match does not say where it came from, so they stay.
SELECT 1;
