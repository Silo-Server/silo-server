-- +goose Up
-- Every writer changes one stamp in its own transaction. A reader compares
-- the complete set, since concurrent writers can commit in either order.
-- Skip busy stamps so writes to independent channels never wait for one
-- another here. The set grows only to the number of concurrent writers.
CREATE TABLE public.tv_lineup_generation (
    writer xid8 PRIMARY KEY DEFAULT pg_current_xact_id()
);

-- +goose StatementBegin
CREATE FUNCTION public.tv_change_lineup_generation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.tv_lineup_generation WHERE writer = pg_current_xact_id()) THEN
        RETURN NULL;
    END IF;
    UPDATE public.tv_lineup_generation SET writer = pg_current_xact_id()
    WHERE writer = (SELECT writer FROM public.tv_lineup_generation LIMIT 1 FOR UPDATE SKIP LOCKED);
    IF NOT FOUND THEN
        INSERT INTO public.tv_lineup_generation DEFAULT VALUES;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- tv_collection_members is a view over the channels, collections and manual
-- memberships below. Of a source only its id and enabled flag enter the base.
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.tv_channels
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OF id, enabled OR DELETE OR TRUNCATE ON public.tv_sources
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.tv_collections
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.tv_collection_channels
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

-- +goose Down
DROP TRIGGER tv_lineup_changed ON public.tv_collection_channels;
DROP TRIGGER tv_lineup_changed ON public.tv_collections;
DROP TRIGGER tv_lineup_changed ON public.tv_sources;
DROP TRIGGER tv_lineup_changed ON public.tv_channels;
DROP FUNCTION public.tv_change_lineup_generation();
DROP TABLE public.tv_lineup_generation;
