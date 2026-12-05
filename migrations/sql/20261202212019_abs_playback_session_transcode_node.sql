-- +goose Up
-- A transcoded (HLS) Audiobookshelf-compatible session records the transcode
-- node that runs its stream, so every API server relays its segments there
-- and a move off a dead node is one compare-and-set on the row. Both columns
-- are NULL while the API servers transcode the session themselves. No
-- foreign key, as no other record of a node's work has one: deleting a node
-- must not rewrite where a session's stream runs.
ALTER TABLE abs_playback_sessions
    ADD COLUMN transcode_node_id integer,
    ADD COLUMN transcode_node_url text,
    ADD COLUMN transcode_move_gen integer NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE abs_playback_sessions
    DROP COLUMN transcode_move_gen,
    DROP COLUMN transcode_node_url,
    DROP COLUMN transcode_node_id;
