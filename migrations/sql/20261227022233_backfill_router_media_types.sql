-- +goose Up
-- The old web editor always saved these types. API-created connections
-- could omit them because the built-in router inferred them from the kind.
UPDATE request_integrations
SET supported_media_types = CASE plugin_config->>'service_kind'
    WHEN 'sonarr' THEN ARRAY['series']
    WHEN 'radarr' THEN ARRAY['movie']
END
WHERE cardinality(supported_media_types) = 0
  AND plugin_config->>'service_kind' IN ('sonarr', 'radarr');

-- +goose Down
-- Preserve the explicit types. They are valid on earlier servers too.
SELECT 1;
