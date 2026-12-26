-- +goose Up
-- Ladder v4 adds w1920 to logos. Make the fence reopen a finished backfill
-- when a server still on v3 publishes a logo without it during a rolling
-- upgrade. The other artwork surfaces kept their widest rung, so their v3
-- triggers stay as they are.
CREATE OR REPLACE TRIGGER media_items_reopen_image_ladder
AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_items
FOR EACH ROW EXECUTE FUNCTION public.reopen_image_ladder_backfill(
    '4',
    'poster_path', 'poster', '%/w1000.%',
    'logo_path', 'logo', '%/w1920.%',
    'backdrop_path', 'backdrop', '%/w2560.%'
);

CREATE OR REPLACE TRIGGER media_item_localizations_reopen_image_ladder
AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_item_localizations
FOR EACH ROW EXECUTE FUNCTION public.reopen_image_ladder_backfill(
    '4',
    'poster_path', 'poster', '%/w1000.%',
    'logo_path', 'logo', '%/w1920.%',
    'backdrop_path', 'backdrop', '%/w2560.%'
);

-- +goose Down
CREATE OR REPLACE TRIGGER media_item_localizations_reopen_image_ladder
AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_item_localizations
FOR EACH ROW EXECUTE FUNCTION public.reopen_image_ladder_backfill(
    '3',
    'poster_path', 'poster', '%/w1000.%',
    'logo_path', 'logo', '%/w1280.%',
    'backdrop_path', 'backdrop', '%/w2560.%'
);

CREATE OR REPLACE TRIGGER media_items_reopen_image_ladder
AFTER INSERT OR UPDATE OF poster_path, logo_path, backdrop_path ON public.media_items
FOR EACH ROW EXECUTE FUNCTION public.reopen_image_ladder_backfill(
    '3',
    'poster_path', 'poster', '%/w1000.%',
    'logo_path', 'logo', '%/w1280.%',
    'backdrop_path', 'backdrop', '%/w2560.%'
);

-- A v3 server caches logos without w1920 and this fence no longer notices, so
-- a later upgrade has to sweep again.
UPDATE public.image_ladder_backfill_state
SET backfilled_version = 3,
    last_attempt_at = NULL,
    updated_at = NOW()
WHERE id = 1 AND backfilled_version > 3;
