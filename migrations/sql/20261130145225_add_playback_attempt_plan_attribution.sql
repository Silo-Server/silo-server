-- +goose Up
-- plan_attribution records which transport each plan of a playback attempt was
-- served on: a JSON value holding every distinct (plan, transport, path
-- generation) the attempt served, in commit order. NULL means no attribution
-- is known: the row was written before this column, a server of an older
-- release wrote it during a rolling deploy, or the attempt ended in a terminal
-- start that served no plan. A column without a default is a catalog-only
-- change; no row is rewritten.
ALTER TABLE playback_v3_attempts ADD COLUMN plan_attribution JSONB;

-- +goose Down
ALTER TABLE playback_v3_attempts DROP COLUMN IF EXISTS plan_attribution;
