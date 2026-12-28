-- +goose Up
-- Migration 001 seeds scanner.file_removal_grace=24h, so a disk that drops out
-- of a storage pool for a weekend cost its titles their collections and edits.
-- A database with no account is a new server: give it seven days. A server
-- already set up keeps its value, which may be its administrator's choice.
UPDATE server_settings
SET value = '7d'
WHERE key = 'scanner.file_removal_grace'
  AND value = '24h'
  AND NOT EXISTS (SELECT 1 FROM users);

-- +goose Down
-- Intentionally a no-op: the stored 7d can't be told apart from an
-- administrator's choice.
SELECT 1;
