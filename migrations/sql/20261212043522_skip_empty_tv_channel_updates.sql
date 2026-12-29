-- +goose Up
-- Opening a healthy channel clears no unsupported mark. Avoid advancing
-- the lineup generation when the UPDATE matched no rows. Keep one trigger
-- call per statement even when a refresh updates many channels.
DROP TRIGGER tv_lineup_changed ON public.tv_channels;
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR DELETE OR TRUNCATE ON public.tv_channels
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.tv_change_lineup_generation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_NAME = 'tv_lineup_updated' THEN
        IF NOT EXISTS (SELECT FROM updated_channels) THEN
            RETURN NULL;
        END IF;
    END IF;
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

CREATE TRIGGER tv_lineup_updated AFTER UPDATE ON public.tv_channels
    REFERENCING NEW TABLE AS updated_channels
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();

-- +goose Down
DROP TRIGGER tv_lineup_updated ON public.tv_channels;
DROP TRIGGER tv_lineup_changed ON public.tv_channels;
CREATE TRIGGER tv_lineup_changed AFTER INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.tv_channels
    FOR EACH STATEMENT EXECUTE FUNCTION public.tv_change_lineup_generation();
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.tv_change_lineup_generation() RETURNS trigger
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
