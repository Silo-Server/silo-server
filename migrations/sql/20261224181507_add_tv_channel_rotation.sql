-- +goose Up
-- A shuffled channel's rotation (internal/tv RebuildRotation): how far each
-- of its shows has come, and each slot's place in the rounds. A slot laid
-- out without a rotation has place 0.
ALTER TABLE tv_virtual_rules ADD COLUMN progress jsonb;
ALTER TABLE tv_epg_programs
    ADD COLUMN turn_round bigint NOT NULL DEFAULT 0,
    ADD COLUMN turn_place double precision NOT NULL DEFAULT 0;

-- +goose Down
-- A rule keeps its rotation and its choice of episodes, which an older
-- server passes over: it plays every episode, in one fixed order.
ALTER TABLE tv_epg_programs DROP COLUMN turn_place, DROP COLUMN turn_round;
ALTER TABLE tv_virtual_rules DROP COLUMN progress;
