-- +goose NO TRANSACTION
-- +goose Up
-- external_ref names a personal collection that an administrator copied into
-- the account through the admin API (copyAdminUserCollection). The caller
-- chooses the opaque value, and a repeat copy with the same reference replaces
-- that profile's copy instead of adding another. Users cannot set it.
ALTER TABLE public.user_personal_collections ADD COLUMN IF NOT EXISTS external_ref text;

-- CONCURRENTLY avoids blocking collection writes during the build; it cannot
-- run inside a transaction, hence the NO TRANSACTION annotation above. The
-- index is dropped first so a retry after a failed build, which leaves an
-- invalid index behind, recovers.
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_personal_collections_external_ref;
CREATE UNIQUE INDEX CONCURRENTLY idx_user_personal_collections_external_ref
ON public.user_personal_collections (user_id, profile_id, external_ref)
WHERE external_ref IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS public.idx_user_personal_collections_external_ref;
ALTER TABLE public.user_personal_collections DROP COLUMN IF EXISTS external_ref;
