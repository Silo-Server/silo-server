-- +goose Up
-- Per-profile onboarding tasks (playback preferences, favorites, watch
-- history, getting the app, and surface tips) for the Postgres user-store
-- backend. The SQLite backend carries the same table via userdb schema v41.
-- scope is the surface for tip.<name> tasks and '' otherwise, so a tip is
-- remembered per surface while other tasks have one row per profile.
-- surface records where the stored state was written. State only moves
-- forward (deferred < dismissed < answered); the store enforces that.
CREATE TABLE IF NOT EXISTS user_profile_onboarding_tasks (
    user_id INTEGER NOT NULL,
    profile_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    scope TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('deferred', 'dismissed', 'answered')),
    surface TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (user_id, profile_id, task_id, scope),
    CONSTRAINT user_profile_onboarding_tasks_user_id_fkey
        FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    -- A write that races the profile's deletion can't leave a row behind.
    CONSTRAINT user_profile_onboarding_tasks_profile_fkey
        FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles(user_id, id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE IF EXISTS user_profile_onboarding_tasks;
