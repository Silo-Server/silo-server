-- +goose Up
-- A retained profile can match a different shared ID later. Keep owner
-- decisions with the local profile and keep the former shared ID for the
-- administrator's edit history only.
CREATE TABLE public.profile_set_detached_overrides (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    previous_sync_id uuid NOT NULL,
    field text NOT NULL CHECK (field NOT IN ('', 'pin')),
    actor_user_id integer,
    at timestamptz NOT NULL,
    revision bigint NOT NULL DEFAULT nextval('public.profile_set_edits_revision_seq'),
    PRIMARY KEY (user_id, profile_id, field),
    FOREIGN KEY (user_id, profile_id) REFERENCES public.user_profiles(user_id, id) ON DELETE CASCADE
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.profile_set_detached_overrides) THEN
        RAISE EXCEPTION 'Rejoin the retained profiles or clear their owner overrides before rolling back';
    END IF;
END $$;
-- +goose StatementEnd
DROP TABLE public.profile_set_detached_overrides;
