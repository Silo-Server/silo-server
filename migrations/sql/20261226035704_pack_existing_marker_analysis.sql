-- +goose Up
-- Only schedule the pass here. The server packs existing payloads after
-- startup, advancing this single row in the transaction that writes them.
CREATE TABLE marker_packing_cursor (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    last_file_id bigint NOT NULL DEFAULT 0,
    last_version integer NOT NULL DEFAULT 0,
    last_config_hash text NOT NULL DEFAULT '',
    through_file_id bigint NOT NULL
);

INSERT INTO marker_packing_cursor (through_file_id)
SELECT media_file_id FROM media_intro_fingerprints
ORDER BY media_file_id DESC LIMIT 1;

-- +goose Down
-- Packed rows use the existing storage format and remain readable.
DROP TABLE marker_packing_cursor;
