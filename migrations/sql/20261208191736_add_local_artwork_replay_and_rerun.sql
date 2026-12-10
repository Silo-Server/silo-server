-- +goose Up
-- The build that wrote a node's heartbeat. Builds before this column leave it
-- NULL, so a row with it empty is a node still running older code. The
-- one-time requeue of refused local artwork waits until no live heartbeat is
-- empty (ReplayRefusedLocalArtwork), so no older worker can park a requeued
-- job again.
ALTER TABLE node_heartbeats ADD COLUMN build_revision TEXT;

-- An explicit re-read (an admin's Refresh, Reset or Complete Refresh) of a job
-- that is running asks its worker to run the job again once it finishes: the
-- running copy may have read the file before the request. MarkSucceeded and
-- MarkFailed return such a row to the queue and clear the flag.
ALTER TABLE metadata_image_cache_jobs ADD COLUMN rerun_requested BOOLEAN NOT NULL DEFAULT false;

-- Whether the one-time requeue of local artwork jobs refused under the old
-- inode checks has run. A single row: this is deployment-wide state.
CREATE TABLE local_artwork_replay_state (
    id      smallint PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    done_at timestamptz
);

INSERT INTO local_artwork_replay_state (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

-- +goose Down
DROP TABLE local_artwork_replay_state;
ALTER TABLE metadata_image_cache_jobs DROP COLUMN rerun_requested;
ALTER TABLE node_heartbeats DROP COLUMN build_revision;
