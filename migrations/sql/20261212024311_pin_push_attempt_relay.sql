-- +goose Up
-- NULL on an already claimed row means a previous sender may have dispatched
-- without recording an owner. A new claim of pending work starts unbound ('').
ALTER TABLE push_delivery_attempts
  ADD COLUMN relay_owner text,
  ADD COLUMN relay_started_at timestamptz,
  ADD COLUMN relay_device_seen_at timestamptz;

-- +goose Down
ALTER TABLE push_delivery_attempts
  DROP COLUMN relay_device_seen_at,
  DROP COLUMN relay_started_at,
  DROP COLUMN relay_owner;
