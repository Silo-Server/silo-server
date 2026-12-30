-- end_cause names what ended a play when end_reason alone does not: an
-- administrator's stop, an administrator command the player never confirmed,
-- the paused timeout or missing playback progress. end_note is the reason the
-- administrator gave. Both belong to the end end_reason records and change
-- only with it. NULL is unknown, which includes every earlier row.

-- +goose Up
ALTER TABLE admin_playback_history
    ADD COLUMN end_cause TEXT,
    ADD COLUMN end_note TEXT;
ALTER TABLE playback_session_lifecycle
    ADD COLUMN end_cause TEXT,
    ADD COLUMN end_note TEXT;

-- +goose Down
ALTER TABLE playback_session_lifecycle
    DROP COLUMN end_note,
    DROP COLUMN end_cause;
ALTER TABLE admin_playback_history
    DROP COLUMN end_note,
    DROP COLUMN end_cause;
