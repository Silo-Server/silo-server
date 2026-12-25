-- +goose Up
-- Turning guests off, or removing the setting, ends every seat and invite.
CREATE OR REPLACE TRIGGER watch_party_guests_switched_off AFTER INSERT OR UPDATE ON server_settings FOR EACH ROW
    WHEN (NEW.key = 'watch_party.guests_enabled' AND lower(btrim(NEW.value)) IS DISTINCT FROM 'true')
    EXECUTE FUNCTION end_watch_party_guests_switched_off();
CREATE OR REPLACE TRIGGER watch_party_guests_switch_removed AFTER DELETE ON server_settings FOR EACH ROW
    WHEN (OLD.key = 'watch_party.guests_enabled') EXECUTE FUNCTION end_watch_party_guests_switched_off();

-- +goose Down
DROP TRIGGER watch_party_guests_switch_removed ON server_settings;
DROP TRIGGER watch_party_guests_switched_off ON server_settings;
