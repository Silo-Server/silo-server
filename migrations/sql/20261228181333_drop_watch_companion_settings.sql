-- +goose Up
-- The understory.* settings replace these four keys, which never shipped in a
-- release. Their values are not carried over. Because watch_companion.enabled
-- let subtitle text go to an AI provider, copying it could turn that back on
-- for an admin who had turned it off (after a restore, or while an older
-- server still wrote the old key). Understory starts off, and an admin turns
-- it on.
DELETE FROM public.server_settings
WHERE key IN ('watch_companion.enabled', 'watch_companion.chat_model',
              'watch_companion.reasoning_effort', 'watch_companion.service_tier');

-- +goose Down
SELECT 1;
