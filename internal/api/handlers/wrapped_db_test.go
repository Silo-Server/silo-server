package handlers

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestWrappedProfileHistoryDB(t *testing.T) {
	ctx := t.Context()
	pool := insightsTestPool(t)
	_, err := pool.Exec(ctx, `
		CREATE TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		CREATE TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL);
		CREATE TABLE history_import_runs (LIKE public.history_import_runs INCLUDING ALL);
		INSERT INTO user_profiles (user_id, id, name, created_at) VALUES
		    (1, 'default', 'Viewer', '2022-01-01Z'), (1, 'other', 'Other', '2022-01-01Z'), (2, 'default', 'Other', '2022-01-01Z');
		INSERT INTO media_items (content_id, type, title, content_rating_age) VALUES
		    ('movie', 'movie', 'Film', 10), ('resume', 'movie', 'Resumed film', 10), ('short', 'movie', 'Short', 10), ('show', 'series', 'Series', 12),
		    ('removed', 'movie', 'Removed', 10), ('private', 'movie', 'Private', 10), ('adult', 'movie', 'Adult', 18);
		INSERT INTO episodes (content_id, series_id, title, season_number, episode_number)
		    VALUES ('ep', 'show', 'Pilot', 1, 1), ('mixed', 'show', 'Mixed', 1, 2),
		           ('outside', 'show', 'Outside', 1, 3), ('orphan', 'show', 'Orphan', 1, 4);
		INSERT INTO episode_libraries (episode_id, media_folder_id)
		    VALUES ('ep', 1), ('mixed', 1), ('mixed', 2), ('outside', 3);
		INSERT INTO media_item_libraries (content_id, media_folder_id)
		    SELECT content_id, 1 FROM media_items;
		INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ('private', 2);
		INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before)
		    VALUES (1, 'default', 'removed', '2025-01-01Z', NULL), (1, 'default', 'movie', '2025-01-01Z', '-infinity');
		INSERT INTO admin_playback_history
		      (session_id, user_id, profile_id, media_item_id, started_at, ended_at, measured, played_seconds, watched_seconds, completed, media_file_id, play_method)
		    SELECT id, uid, profile, item, started, started + interval '1 minute', measured, seconds, 500, done, 1, 'direct' FROM (VALUES
		      ('previous owner', 1, 'default', 'movie', timestamptz '2021-01-01Z', true, 50, true),
		      ('no progress', 1, 'default', 'movie', '2022-01-01Z', true, 0, false),
		      ('first', 1, 'default', 'movie', '2024-01-01 07:59Z', true, 40, true),
		      ('resume', 1, 'default', 'resume', '2024-01-01 08:00Z', true, 20, false),
		      ('finish', 1, 'default', 'resume', '2024-01-01 09:00Z', true, 20, false),
		      ('rewatch', 1, 'default', 'movie', '2024-01-01 10:00Z', false, 0, false),
		      ('brief', 1, 'default', 'short', '2024-01-01 11:00Z', true, 4, false),
		      ('episode', 1, 'default', 'ep', '2025-01-01 07:59Z', true, 15, true),
		      ('disabled file', 1, 'default', 'mixed', '2024-01-01 12:00Z', true, 50, true),
		      ('other library', 1, 'default', 'outside', '2024-01-01 13:00Z', true, 50, true),
		      ('no file', 1, 'default', 'orphan', '2024-01-01 14:00Z', true, 50, true),
		      ('next year', 1, 'default', 'ep', '2025-01-01 08:00Z', true, 50, true),
		      ('denied', 1, 'default', 'private', '2024-02-01Z', true, 50, true),
		      ('restricted', 1, 'default', 'adult', '2024-02-01Z', true, 50, true),
		      ('hidden', 1, 'default', 'removed', '2024-03-01Z', true, 50, true),
		      ('sibling', 1, 'other', 'movie', '2024-04-01Z', true, 50, true),
		      ('another account', 2, 'default', 'movie', '2024-05-01Z', true, 50, true)
		    ) s(id,uid,profile,item,started,measured,seconds,done);
		INSERT INTO history_import_runs (id, user_id, profile_id, source_type, connection_mode, completed_at, status, history_created) VALUES
		    ('no watches', 1, 'default', 'plex', 'plex_oauth', '2022-03-01Z', 'completed', 0),
		    ('partial', 1, 'default', 'plex', 'plex_oauth', '2022-04-01Z', 'failed', 5),
		    ('other user', 2, 'default', 'plex', 'plex_oauth', '2022-05-01Z', 'completed', 7),
		    ('other profile', 1, 'other', 'emby', 'custom', '2022-06-01Z', 'completed', 9),
		    ('first', 1, 'default', 'plex', 'plex_oauth', '2023-06-01Z', 'completed', 10),
		    ('repeat', 1, 'default', 'plex', 'plex_oauth', '2024-06-01Z', 'completed', 3);
	`)
	if err != nil {
		t.Fatal(err)
	}
	svc := &WrappedService{Pool: pool, Stores: pgstore.NewPostgresProvider(pool)}
	viewer := PersonalListViewer{UserID: 1, ProfileID: "default", Access: catalog.AccessFilter{AllowedLibraryIDs: []int{1}, DisabledLibraryIDs: []int{2}}}
	viewer.Access.MaxContentRating = "PG-13"
	got, err := svc.Read(ctx, viewer, 2024, "America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	if got.WatchSeconds != 119 || !got.Estimated || got.ActiveDays != 2 || got.BusiestDay != "2024-01-01" || got.BusiestDaySeconds != 104 ||
		len(got.Months) != 12 || got.Months[0] != 104 || got.Months[11] != 15 || got.Movies != 2 || got.Episodes != 1 {
		t.Errorf("unexpected visible year: %+v", got)
	}
	if got.FirstWatchedAt == nil || !got.FirstWatchedAt.Equal(time.Date(2024, 1, 1, 7, 59, 0, 0, time.UTC)) ||
		len(got.Imports) != 1 || got.Imports[0].Source != "plex" || !got.Imports[0].CompletedAt.Equal(time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("unexpected lifetime milestones: %+v", got)
	}
	viewer.Access = catalog.AccessFilter{}
	unrestricted, err := svc.Read(ctx, viewer, 2024, "America/Los_Angeles")
	if err != nil || unrestricted.Episodes != 3 {
		t.Errorf("unrestricted episodes with current library membership: %+v, %v", unrestricted, err)
	}
	viewer.Access.AllowedLibraryIDs = []int{}
	empty, err := svc.Read(ctx, viewer, 2024, "UTC")
	if err != nil || empty.WatchSeconds != 0 || empty.FirstWatchedAt != nil || empty.ActiveDays != 0 || len(empty.Imports) != 1 {
		t.Errorf("import without visible sessions: %+v, %v", empty, err)
	}
	if _, err := svc.Read(ctx, viewer, time.Now().UTC().Year()+1, "UTC"); !errors.Is(err, ErrInvalidInsightsQuery) {
		t.Errorf("future year: %v, want invalid query", err)
	}
	if _, err := svc.Read(ctx, viewer, 2024, "Local"); !errors.Is(err, ErrInvalidInsightsQuery) {
		t.Errorf("server-local time: %v, want invalid query", err)
	}
	svc.Stores = testUserStoreProvider{store: newProfileTestStore(t)}
	if _, err := svc.Read(ctx, viewer, 2024, "UTC"); !errors.Is(err, ErrWrappedUnavailable) {
		t.Errorf("external profile read: %v, want unavailable", err)
	}
}
