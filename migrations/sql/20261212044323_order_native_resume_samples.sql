-- +goose Up
-- Native progress keeps the sample's original time even when hidden history
-- pushes updated_at forward. Other writers continue to order by updated_at.
ALTER TABLE user_watch_progress
    ADD COLUMN resume_at timestamptz,
    ADD COLUMN resume_session_id text;

-- A row without a sample time is ordered by updated_at. A date ahead of the
-- clock (raised past a history reset, or a webhook's date) would refuse every
-- new sample until the clock passed it, so order those rows at the upgrade.
UPDATE user_watch_progress SET resume_at = now() WHERE updated_at > now();

-- An older server or a non-playback writer can replace a resume point without
-- knowing about the sample columns. A hint or watched latch update leaves
-- updated_at alone and must keep the sample. So must a provider-ID merge that
-- assigns updated_at its own value and keeps the destination's position.
-- +goose StatementBegin
CREATE FUNCTION clear_replaced_resume_sample() RETURNS trigger AS $$
BEGIN
    NEW.resume_at := NULL;
    NEW.resume_session_id := NULL;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd
CREATE TRIGGER clear_replaced_resume_sample
    BEFORE UPDATE OF updated_at ON user_watch_progress
    FOR EACH ROW WHEN (OLD.resume_at IS NOT NULL AND NEW.resume_at = OLD.resume_at
                       AND NEW.resume_session_id IS NOT DISTINCT FROM OLD.resume_session_id
                       AND (NEW.updated_at IS DISTINCT FROM OLD.updated_at
                            OR NEW.position_seconds IS DISTINCT FROM OLD.position_seconds))
    EXECUTE FUNCTION clear_replaced_resume_sample();

-- +goose Down
DROP TRIGGER clear_replaced_resume_sample ON user_watch_progress;
DROP FUNCTION clear_replaced_resume_sample();
ALTER TABLE user_watch_progress DROP COLUMN resume_session_id, DROP COLUMN resume_at;
