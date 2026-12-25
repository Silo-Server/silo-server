-- +goose Up
-- What the last build of a scheduled channel's timeline found, for the
-- administrator's view of the channel: when the timeline was last built from
-- this rule, and how many files the rule's selector matched then. Both are
-- NULL until the rule's first build, and again after the rule is replaced.
ALTER TABLE tv_virtual_rules
    ADD COLUMN built_at timestamptz,
    ADD COLUMN built_candidates integer;

-- +goose Down
ALTER TABLE tv_virtual_rules
    DROP COLUMN built_candidates,
    DROP COLUMN built_at;
