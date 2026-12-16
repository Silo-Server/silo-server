-- +goose Up
CREATE TABLE watch_party_host_options (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    auto_advance boolean NOT NULL DEFAULT true,
    guests_can_seek boolean NOT NULL DEFAULT false,
    PRIMARY KEY (user_id, profile_id),
    FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE watch_party_host_options;
