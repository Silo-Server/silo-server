-- +goose Up
-- What an administrator says of the kinds of live programs
-- (internal/tv/programkind). tv_sources.infer_program_kinds: whether the
-- server works out a kind the guide does not state, for the source's
-- channels. tv_channels.program_kind: the kind of every program on the
-- channel, '' for as it is worked out, 'none' for no kind. Both decide what
-- a lineup shows, so a write of either starts another lineup generation (any
-- write of tv_channels does already). Adding a column with a constant
-- default leaves the rows as they are.
ALTER TABLE public.tv_sources
    ADD COLUMN infer_program_kinds boolean NOT NULL DEFAULT true;
ALTER TABLE public.tv_channels
    ADD COLUMN program_kind text NOT NULL DEFAULT '';

DROP TRIGGER tv_lineup_changed ON public.tv_sources;
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OF id, enabled, infer_program_kinds OR DELETE OR TRUNCATE ON public.tv_sources
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

-- +goose Down
DROP TRIGGER tv_lineup_changed ON public.tv_sources;
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OF id, enabled OR DELETE OR TRUNCATE ON public.tv_sources
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

ALTER TABLE public.tv_channels
    DROP COLUMN program_kind;
ALTER TABLE public.tv_sources
    DROP COLUMN infer_program_kinds;
