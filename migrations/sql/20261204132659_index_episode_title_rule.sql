-- +goose NO TRANSACTION
-- +goose Up
-- A smart collection's title and show-title rules render
-- LOWER(BTRIM(<column>)) = LOWER($n) (catalog.textRuleClause). Each index below
-- holds that rule's expression for one path, so an equality rule reads the
-- index instead of every row: idx_episodes_title_rule is the episode relation's
-- title after the planner pulls the relation up, and
-- idx_episode_catalog_entries_title_rule is the one-library path's ece.title.
-- Each expression is the rendered one, and changes with it.
--
-- They are hash indexes, not B-tree. A B-tree rejects an entry over 2,704
-- bytes. An episode can store a long title with a shorter Sort Title (the
-- metadata editor and the metadata service accept one), and
-- episode_catalog_entries stores the same rendered title, so a B-tree would
-- fail that write, or this migration at start. A hash index stores the hash of
-- the value, so any length builds.
--
-- CONCURRENTLY avoids blocking episode writes during the build; it cannot run
-- inside a transaction, hence the NO TRANSACTION annotation above. Each index
-- is dropped first so a retry after a failed build, which leaves an invalid
-- index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_title_rule;
CREATE INDEX CONCURRENTLY idx_episodes_title_rule
ON public.episodes
USING hash (LOWER(BTRIM(COALESCE(NULLIF(BTRIM(title), ''), 'Episode ' || episode_number::text))));

DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_title_rule;
CREATE INDEX CONCURRENTLY idx_episode_catalog_entries_title_rule
ON public.episode_catalog_entries
USING hash (LOWER(BTRIM(title)));

-- A new expression index has no statistics until its table is analyzed, and
-- the planner prices an equality on it at a default selectivity, so it keeps
-- choosing idx_episode_catalog_entries_parent_count or
-- idx_episode_catalog_entries_air_date instead. Autoanalyze would fix that
-- whenever it next visits each table, which on a table this size can be hours.
-- ANALYZE reads a sample of at most 30,000 rows from at most 30,000 pages
-- (about 240 MB) at the default statistics target, whatever the table's size,
-- and takes the SHARE UPDATE EXCLUSIVE lock, which does not block reads or
-- writes but waits for a VACUUM or ANALYZE already running on the table. It
-- runs once per install, at upgrade, after the index builds, so a retry after
-- a failed build reaches it too. The same pattern as
-- 20260904144457_continue_watching_planner_stats.sql.
ANALYZE public.episodes;
ANALYZE public.episode_catalog_entries;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episode_catalog_entries_title_rule;
DROP INDEX CONCURRENTLY IF EXISTS public.idx_episodes_title_rule;
