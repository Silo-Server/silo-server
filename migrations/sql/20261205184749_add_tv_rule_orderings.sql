-- +goose Up
-- More orders a scheduled channel can play in, named for what they do. The
-- order "aired" was always oldest first and takes that name; a channel keeps
-- its order, so no timeline changes. The rule's selector column is not
-- touched: a rule stored in the shape rules had before is still read as it
-- was (internal/tv RuleContent).
ALTER TABLE tv_virtual_rules DROP CONSTRAINT tv_virtual_rules_ordering_check;
UPDATE tv_virtual_rules SET ordering = 'oldest_first' WHERE ordering = 'aired';
ALTER TABLE tv_virtual_rules ADD CONSTRAINT tv_virtual_rules_ordering_check
    CHECK (ordering IN ('shuffle', 'shuffle_shows', 'oldest_first', 'newest_first', 'added', 'collection_order'));

-- Coming back up after a roll back: give each channel the rule the roll back
-- set aside (see Down), unless an administrator changed the channel's rule
-- on the older server meanwhile. A rule the roll back replaced is restored
-- only while the replacement is still what is stored; one it removed only
-- while the channel still has none. On a database that was never rolled
-- back the table is made empty here and dropped again.
CREATE TABLE IF NOT EXISTS tv_virtual_rules_rolled_back (
    channel_id text PRIMARY KEY REFERENCES tv_channels (id) ON DELETE CASCADE,
    selector jsonb NOT NULL,
    ordering text NOT NULL,
    seed bigint NOT NULL,
    anchor_at timestamptz NOT NULL,
    left_selector jsonb,
    left_ordering text
);
UPDATE tv_virtual_rules r
SET selector = k.selector, ordering = k.ordering, revision = r.revision + 1, built_at = NULL, built_candidates = NULL
FROM tv_virtual_rules_rolled_back k
WHERE k.channel_id = r.channel_id AND k.left_selector IS NOT NULL
  AND r.selector = k.left_selector AND r.ordering = CASE k.left_ordering WHEN 'aired' THEN 'oldest_first' ELSE k.left_ordering END;
INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at)
SELECT k.channel_id, k.selector, k.ordering, k.seed, k.anchor_at
FROM tv_virtual_rules_rolled_back k
WHERE k.left_selector IS NULL
ON CONFLICT (channel_id) DO NOTHING;
-- The channel's validator covers its rule.
UPDATE tv_channels SET revision = revision + 1 WHERE id IN (SELECT channel_id FROM tv_virtual_rules_rolled_back);
DROP TABLE tv_virtual_rules_rolled_back;

-- +goose Down
-- The older server reads a rule only as a selector (library_ids, genres,
-- series_id, library_collection_id) with the order shuffle, aired or added,
-- and refuses to build a channel whose rule has any other member. So a roll
-- back leaves every channel with a rule that server can read, or with none:
--
--   * A rule that is already a selector keeps its selector. An order the
--     older server does not know becomes the nearest it does (shuffle_shows
--     to shuffle, the others to aired).
--   * A rule of sources and a filter that says no more than a selector can
--     (at most one series and one manual or synced library collection,
--     together only when a title must be in both; libraries; one group of
--     "genre is" rules joined by any; movies and episodes both) is rewritten
--     as that selector, and plays what it played.
--   * Any other rule is removed. The channel reads "no rule" on the older
--     server and keeps the slots already stored until they run out; nothing
--     the older server could build would be what the rule asked for.
--
-- Every rule changed or removed here is first set aside, whole, in
-- tv_virtual_rules_rolled_back, with what was left in its place, so that
-- migrating up again restores it and its order (see Up). The table is
-- dropped by that Up; the older server never reads it.
CREATE TABLE tv_virtual_rules_rolled_back (
    channel_id text PRIMARY KEY REFERENCES tv_channels (id) ON DELETE CASCADE,
    selector jsonb NOT NULL,
    ordering text NOT NULL,
    seed bigint NOT NULL,
    anchor_at timestamptz NOT NULL,
    -- What the roll back left as the channel's rule; NULL when it left none.
    left_selector jsonb,
    left_ordering text
);
INSERT INTO tv_virtual_rules_rolled_back (channel_id, selector, ordering, seed, anchor_at, left_selector, left_ordering)
SELECT r.channel_id, r.selector, r.ordering, r.seed, r.anchor_at,
    CASE
        WHEN NOT r.selector ? 'version' THEN r.selector
        WHEN s.expressible THEN jsonb_strip_nulls(jsonb_build_object(
            'library_ids', NULLIF(r.selector #> '{filter,library_ids}', '[]'::jsonb),
            'genres', (SELECT jsonb_agg(rule -> 'value') FROM jsonb_array_elements(r.selector #> '{filter,groups,0,rules}') rule),
            'series_id', r.selector #>> '{sources,series_ids,0}',
            'library_collection_id', r.selector #>> '{sources,library_collection_ids,0}'))
    END,
    CASE r.ordering
        WHEN 'oldest_first' THEN 'aired' WHEN 'newest_first' THEN 'aired' WHEN 'collection_order' THEN 'aired'
        WHEN 'shuffle_shows' THEN 'shuffle' ELSE r.ordering END
FROM tv_virtual_rules r
CROSS JOIN LATERAL (
    SELECT COALESCE(jsonb_array_length(NULLIF(r.selector #> '{sources,library_collection_ids}', 'null'::jsonb)), 0) AS collections,
           COALESCE(jsonb_array_length(NULLIF(r.selector #> '{sources,series_ids}', 'null'::jsonb)), 0) AS series,
           COALESCE(jsonb_array_length(NULLIF(r.selector #> '{filter,groups}', 'null'::jsonb)), 0) AS groups
) n
CROSS JOIN LATERAL (
    SELECT n.collections <= 1 AND n.series <= 1 AND n.groups <= 1
        -- A series and a collection narrow each other in a selector.
        AND (n.collections + n.series < 2 OR r.selector #>> '{sources,match}' = 'all')
        AND COALESCE(r.selector #>> '{filter,media_scope}', 'video') = 'video'
        -- A selector's genres are "genre is" rules, any of which may match.
        AND (n.groups = 0 OR (
            jsonb_array_length(r.selector #> '{filter,groups,0,rules}') >= 1
            AND (jsonb_array_length(r.selector #> '{filter,groups,0,rules}') = 1 OR r.selector #>> '{filter,groups,0,match}' = 'any')
            AND NOT EXISTS (
                SELECT 1 FROM jsonb_array_elements(r.selector #> '{filter,groups,0,rules}') rule
                WHERE rule ->> 'field' <> 'genre' OR rule ->> 'op' <> 'is' OR jsonb_typeof(rule -> 'value') <> 'string')))
        -- A selector reads a collection's stored members, and a smart one has none.
        AND NOT EXISTS (
            SELECT 1 FROM library_collections lc
            WHERE lc.id = r.selector #>> '{sources,library_collection_ids,0}' AND lower(btrim(lc.collection_type)) = 'smart')
        -- A selector must name something.
        AND (n.collections + n.series + n.groups > 0
            OR COALESCE(jsonb_array_length(NULLIF(r.selector #> '{filter,library_ids}', 'null'::jsonb)), 0) > 0) AS expressible
) s
WHERE r.selector ? 'version' OR r.ordering NOT IN ('shuffle', 'oldest_first', 'added');

DELETE FROM tv_virtual_rules r USING tv_virtual_rules_rolled_back k
WHERE k.channel_id = r.channel_id AND k.left_selector IS NULL;
UPDATE tv_virtual_rules r
SET selector = k.left_selector, revision = r.revision + 1, built_at = NULL, built_candidates = NULL
FROM tv_virtual_rules_rolled_back k
WHERE k.channel_id = r.channel_id AND k.left_selector IS NOT NULL AND r.selector <> k.left_selector;
UPDATE tv_channels SET revision = revision + 1 WHERE id IN (SELECT channel_id FROM tv_virtual_rules_rolled_back);

ALTER TABLE tv_virtual_rules DROP CONSTRAINT tv_virtual_rules_ordering_check;
UPDATE tv_virtual_rules SET ordering = CASE ordering
    WHEN 'oldest_first' THEN 'aired'
    WHEN 'newest_first' THEN 'aired'
    WHEN 'collection_order' THEN 'aired'
    WHEN 'shuffle_shows' THEN 'shuffle'
    ELSE ordering END;
ALTER TABLE tv_virtual_rules ADD CONSTRAINT tv_virtual_rules_ordering_check
    CHECK (ordering IN ('shuffle', 'aired', 'added'));
