-- +goose Up
-- +goose StatementBegin

-- Every file, episode and film a scan or match adds queues its change through
-- this function, one or two at a time. Postgres expects ten rows in an array it
-- doesn't know, so a kept plan looked dearer than a new one, and it planned the
-- INSERT and its three lookups again on every call. In a first scan that took
-- several times as long as running them.
--
-- A kept plan suits every call: each lookup finds one row by content_id.
-- Sequential scans are off because Postgres does keep a plan made while the
-- tables are nearly empty, as in a library's first scan, and that one read them
-- whole for every later change. Index-only scans are off for the same reason:
-- on empty tables, reading all of a small index that only includes content_id
-- looks as cheap as looking the ID up.
ALTER FUNCTION public.catalog_item_change_queue(text, text[], text[], integer[])
    SET plan_cache_mode = 'force_generic_plan'
    SET enable_seqscan = off
    SET enable_indexonlyscan = off;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER FUNCTION public.catalog_item_change_queue(text, text[], text[], integer[])
    RESET plan_cache_mode
    RESET enable_seqscan
    RESET enable_indexonlyscan;
-- +goose StatementEnd
