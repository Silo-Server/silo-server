-- +goose Up
-- Older replicas also write TV settings during a rolling upgrade. Revoke
-- worker leases in the same transaction, before a schedule can reappear.
-- Workers wait for both switches to be on before rebuilding.
-- +goose StatementBegin
CREATE FUNCTION tv_requeue_personal_settings() RETURNS trigger LANGUAGE plpgsql AS '
BEGIN
    -- Administrators and holders of an all-channel allowance retain access
    -- across mode changes. Reactivating a server switch affects every owner.
    UPDATE tv_personal_channels c
       SET build_state = ''pending'', built_policy = '''', built_revision = 0,
           built_at = NULL, refresh_at = now(), failures = 0
      FROM users u
     WHERE u.id = c.user_id
       AND (NEW.key <> ''tv.access_mode'' OR (u.role IS DISTINCT FROM ''admin'' AND NOT EXISTS (
           SELECT FROM tv_access_allowances a WHERE a.target = ''all''
             AND (a.access_group_id = u.access_group_id OR
                 (a.user_id = c.user_id AND (a.profile_id IS NULL OR a.profile_id = c.profile_id)))
       )));
    RETURN NULL;
END;
';
-- +goose StatementEnd

-- Absent switches are off and a missing access mode means everyone.
CREATE TRIGGER tv_personal_settings_insert AFTER INSERT ON server_settings
    FOR EACH ROW WHEN (
        (NEW.key IN ('tv.enabled', 'tv.personal_channels_enabled') AND NEW.value = 'true')
        OR (NEW.key = 'tv.access_mode' AND NEW.value <> 'everyone')
    ) EXECUTE FUNCTION tv_requeue_personal_settings();

CREATE TRIGGER tv_personal_settings_update AFTER UPDATE OF value ON server_settings
    FOR EACH ROW WHEN (
        (NEW.key IN ('tv.enabled', 'tv.personal_channels_enabled') AND NEW.value = 'true' AND OLD.value <> 'true')
        OR (NEW.key = 'tv.access_mode' AND (NEW.value = 'everyone') <> (OLD.value = 'everyone'))
    ) EXECUTE FUNCTION tv_requeue_personal_settings();

-- +goose Down
DROP TRIGGER tv_personal_settings_update ON server_settings;
DROP TRIGGER tv_personal_settings_insert ON server_settings;
DROP FUNCTION tv_requeue_personal_settings();
