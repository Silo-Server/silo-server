-- +goose Up
-- Match the access editor's cursor order so a later page can seek
-- directly to the next subject before checking target membership.
CREATE INDEX IF NOT EXISTS tv_access_allowances_page_idx ON tv_access_allowances (
    (CASE WHEN access_group_id IS NOT NULL THEN 0 WHEN profile_id IS NULL THEN 1 ELSE 2 END),
    COALESCE(access_group_id, 0), COALESCE(user_id, 0), COALESCE(profile_id, '') COLLATE "C");

-- +goose Down
DROP INDEX IF EXISTS public.tv_access_allowances_page_idx;
