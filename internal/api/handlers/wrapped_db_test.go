package handlers

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestWrappedProfileHistoryDB(t *testing.T) {
	ctx := t.Context()
	pool := insightsTestPool(t)
	_, err := pool.Exec(ctx, `
		CREATE TABLE user_history_hidden_items (LIKE public.user_history_hidden_items INCLUDING ALL);
		CREATE TABLE episode_libraries (LIKE public.episode_libraries INCLUDING ALL);
		CREATE TABLE history_import_runs (LIKE public.history_import_runs INCLUDING ALL);
		CREATE TABLE item_people (LIKE public.item_people INCLUDING ALL);
		CREATE TABLE people (LIKE public.people INCLUDING ALL);
		CREATE TABLE media_item_localizations (LIKE public.media_item_localizations INCLUDING ALL);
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
		-- These sessions belonged to a removed item before a catalog split.
		-- The destination's cutoff alone would allow both back into the recap.
		INSERT INTO admin_playback_history
		    (session_id, user_id, profile_id, media_item_id, started_at, ended_at, measured, played_seconds, history_removed, media_file_id, play_method)
		    SELECT id, 1, 'default', 'movie', started, started + interval '1 minute', true, 60, true, 1, 'direct'
		    FROM (VALUES ('removed first', timestamptz '2023-02-01Z'), ('removed in year', '2024-06-01Z')) s(id, started);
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
	if got.FirstTitle == nil || got.FirstTitle.Title != "Resumed film" || got.FirstTitle.Day != "2024-01-01" ||
		got.LatestTitle == nil || got.LatestTitle.Title != "Series" || got.LatestTitle.Day != "2024-12-31" ||
		len(got.TopMovies) != 2 || got.TopMovies[0].Title != "Film" || got.TopMovies[0].WatchSeconds != 60 ||
		len(got.TopSeries) != 1 || got.TopSeries[0].Episodes != 1 || got.TopSeries[0].WatchSeconds != 15 ||
		len(got.MonthlyWinners) != 2 || got.MonthlyWinners[0].Month != 1 || got.MonthlyWinners[1].Month != 12 ||
		got.EpisodeRun != nil || got.Rewatch != nil || got.UsualHour == nil || *got.UsualHour != 0 {
		t.Errorf("hidden, removed, cross-profile or false starts in highlights: %+v", got)
	}
	viewer.Access = catalog.AccessFilter{}
	unrestricted, err := svc.Read(ctx, viewer, 2024, "America/Los_Angeles")
	if err != nil || unrestricted.Episodes != 3 {
		t.Errorf("unrestricted episodes with current library membership: %+v, %v", unrestricted, err)
	}
	viewer.Access.AllowedLibraryIDs = []int{}
	empty, err := svc.Read(ctx, viewer, 2024, "UTC")
	if err != nil || empty.WatchSeconds != 0 || empty.FirstWatchedAt != nil || empty.ActiveDays != 0 || len(empty.Imports) != 1 || empty.UsualHour != nil || empty.FirstTitle != nil || len(empty.TopSeries) != 0 {
		t.Errorf("import without visible sessions: %+v, %v", empty, err)
	}
	if _, err := svc.Read(ctx, viewer, time.Now().UTC().Year()+1, "UTC"); !errors.Is(err, ErrInvalidInsightsQuery) {
		t.Errorf("future year: %v, want invalid query", err)
	}
	if _, err := svc.Read(ctx, viewer, 2024, "Local"); !errors.Is(err, ErrInvalidInsightsQuery) {
		t.Errorf("server-local time: %v, want invalid query", err)
	}
	t.Run("invitations", func(t *testing.T) { checkWrappedInvitation(t, svc) })
	t.Run("multipart and brief episodes", func(t *testing.T) { checkWrappedPeriodRanking(t, svc) })
	t.Run("highlights", func(t *testing.T) { checkWrappedHighlights(t, svc) })
	svc.Stores = testUserStoreProvider{store: newProfileTestStore(t)}
	if _, err := svc.Read(ctx, viewer, 2024, "UTC"); !errors.Is(err, ErrWrappedUnavailable) {
		t.Errorf("external profile read: %v, want unavailable", err)
	}
}

// The recording crosses the spring clock change. The two full watches
// overlap a duplicate stream and a resume, neither of which is a new watch.
func checkWrappedHighlights(t *testing.T, svc *WrappedService) {
	t.Helper()
	ctx := t.Context()
	_, err := svc.Pool.Exec(ctx, `
		INSERT INTO user_profiles (user_id, id, name, created_at) VALUES (3, 'default', 'Viewer', '2022-01-01Z');
		INSERT INTO media_files (id, content_id, media_folder_id, file_path) VALUES (1, 'movie', 1, '/movie.mkv');
		INSERT INTO episodes (content_id, series_id, title, season_number, episode_number)
		    VALUES ('ep2', 'show', 'Two', 1, 5), ('ep3', 'show', 'Three', 1, 6);
		INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ('ep2', 1), ('ep3', 1);
		UPDATE media_items SET year=1989, genres=ARRAY['Drama', 'Mystery'], poster_path='movie/poster/w780.jpg' WHERE content_id='movie';
		UPDATE media_items SET year=2002, genres=ARRAY['Comedy','Drama'], poster_path='https://example.com/poster' WHERE content_id='show';
		INSERT INTO people (id, name) VALUES (1, 'Lead'), (2, 'One title'), (3, 'Director');
		INSERT INTO item_people (id, content_id, person_id, kind, "character") VALUES
		    (1, 'movie', 1, 1, ''), (2, 'show', 1, 1, ''), (3, 'private', 1, 1, ''),
		    (4, 'movie', 2, 1, 'One'), (5, 'movie', 2, 1, 'Two'), (6, 'movie', 2, 1, 'Three'),
		    (7, 'movie', 3, 2, ''), (8, 'show', 3, 2, '');
		INSERT INTO admin_playback_history
		    (session_id,user_id,profile_id,media_item_id,started_at,ended_at,measured,played_seconds,
		     duration_seconds,start_position_seconds,completed,media_file_id,play_method)
		    SELECT id,3,'default',item,started,started+interval '100 seconds',true,seconds,100,position_sec,true,1,'direct'
		    FROM (VALUES
		        ('watch', 'movie', timestamptz '2024-03-10 03:00Z', 100, 0),
		        ('overlap', 'movie', '2024-03-10 03:01Z', 100, 0),
		        ('resumed', 'movie', '2024-03-10 06:00Z', 100, 65),
		        ('again', 'movie', '2024-03-11 02:00Z', 100, 0),
		        ('private title', 'private', '2024-03-11 02:00Z', 900, 0),
		        ('run one', 'ep', '2024-03-12 02:00Z', 40, 0),
		        ('run two', 'ep2', '2024-03-12 03:00Z', 50, 0),
		        ('run three', 'ep3', '2024-03-12 04:00Z', 60, 0),
		        ('run repeat', 'ep3', '2024-03-12 05:00Z', 50, 0),
		        ('later', 'ep', '2024-04-02 02:00Z', 100, 0),
		        ('earliest tied', 'short', '2024-07-01 17:00Z', 100, 0),
		        ('later tied', 'resume', '2024-07-01 18:00Z', 100, 0),
		        ('last tied', 'adult', '2024-07-01 19:00Z', 100, 0)
		    ) s(id,item,started,seconds,position_sec);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.NewMediaItemLocalizationRepository(svc.Pool).Upsert(ctx, &models.MediaItemLocalization{
		ContentID: "movie", Language: "fr", Title: "Cinéma",
	}); err != nil {
		t.Fatal(err)
	}
	signer := artworkurl.NewSigner("wrapped-test", time.Hour)
	svc.Posters = artworkurl.NewItemPosters("wrapped-test", time.Hour, nil, signer)
	svc.Details = catalog.NewDetailService(catalog.NewItemRepository(svc.Pool), nil, nil, nil, nil)
	viewer := PersonalListViewer{UserID: 3, ProfileID: "default", Access: catalog.AccessFilter{DisabledLibraryIDs: []int{2}, ProfilePreferredLanguage: "fr"}}
	got, err := svc.Read(ctx, viewer, 2024, "America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	if got.Rewatch == nil || got.Rewatch.Title != "Cinéma" || got.Rewatch.Watches != 2 ||
		got.EpisodeRun == nil || got.EpisodeRun.Day != "2024-03-11" || got.EpisodeRun.Episodes != 3 ||
		len(got.TopSeries) != 1 || got.TopSeries[0].Episodes != 3 || got.TopSeries[0].WatchSeconds != 300 ||
		len(got.TopMovies) != 3 || got.TopMovies[1].Title != "Short" || got.TopMovies[2].Title != "Resumed film" ||
		len(got.MonthlyWinners) != 3 || got.MonthlyWinners[2].Title != "Short" ||
		got.MonthlyWinners[0].Title != "Cinéma" || got.MonthlyWinners[1].Title != "Series" || got.MonthlyWinners[1].WatchSeconds != 100 {
		t.Fatalf("unexpected title highlights: %+v", got)
	}
	if _, ok := signer.SignedKey(got.Rewatch.PosterURL, time.Now()); !ok || got.TopSeries[0].PosterURL != "" {
		t.Error("only stored artwork should receive a signed URL")
	}
	if got.Actor != "Lead" || got.ActorTitles != 2 || got.Decade != 1980 || got.Genre != "Drama" ||
		got.LongestStreak != 3 || got.StreakStart != "2024-03-09" || got.UsualHour == nil || *got.UsualHour != 19 {
		t.Errorf("unexpected cast, genres or local time highlights: %+v", got)
	}
}

// The series leads on time (50 + 20 seconds), but only its middle episode
// qualifies. The movie was watched once in two individually completed parts.
func checkWrappedPeriodRanking(t *testing.T, svc *WrappedService) {
	t.Helper()
	ctx := t.Context()
	_, err := svc.Pool.Exec(ctx, `
		INSERT INTO user_profiles (user_id, id, name, created_at) VALUES (4, 'default', 'Movie night', '2022-01-01Z');
		INSERT INTO media_files (id, content_id, media_folder_id, file_path, presentation_kind, presentation_part_index, presentation_part_total)
		    VALUES (10, 'movie', 1, '/film-cd1.mkv', 'multipart_movie', 1, 2),
		           (11, 'movie', 1, '/film-cd2.mkv', 'multipart_movie', 2, 2),
		           (12, 'movie', 1, '/film.mkv', '', NULL, NULL);
		INSERT INTO admin_playback_history
		    (session_id,user_id,profile_id,media_item_id,started_at,ended_at,measured,played_seconds,
		     duration_seconds,completed,media_file_id,effective_media_file_id,play_method)
		    SELECT id,4,'default',item,started,started+interval '1 minute',true,seconds,30,
		        item='movie',requested,delivered,'direct'
		    FROM (VALUES
		        ('preview', 'mixed', timestamptz '2024-05-01Z', 10, 9, NULL),
		        ('part one', 'movie', '2024-05-02Z', 30, 12, 10),
		        ('middle', 'ep', '2024-05-03Z', 50, 8, NULL),
		        ('part two', 'movie', '2024-05-04Z', 30, 11, NULL),
		        ('later preview', 'mixed', '2024-05-05Z', 10, 9, NULL)
		    ) s(id,item,started,seconds,requested,delivered);
	`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.Read(ctx, PersonalListViewer{UserID: 4, ProfileID: "default"}, 2024, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if got.Rewatch != nil || got.WatchSeconds != 130 || len(got.TopMovies) != 1 || got.TopMovies[0].WatchSeconds != 60 {
		t.Errorf("two parts counted as repeat viewings or lost time: %+v", got)
	}
	if len(got.MonthlyWinners) != 1 || got.MonthlyWinners[0].Kind != "series" || got.MonthlyWinners[0].WatchSeconds != 70 ||
		len(got.TopSeries) != 1 || got.TopSeries[0].WatchSeconds != 70 || got.TopSeries[0].Episodes != 1 ||
		got.FirstTitle == nil || got.FirstTitle.Day != "2024-05-02" || got.LatestTitle == nil || got.LatestTitle.Day != "2024-05-04" {
		t.Errorf("incorrect ranking or brief episode leaked into qualifying dates: %+v", got)
	}
}

func checkWrappedInvitation(t *testing.T, svc *WrappedService) {
	t.Helper()
	ctx := t.Context()
	_, err := svc.Pool.Exec(ctx, `
		CREATE TABLE user_profile_onboarding (LIKE public.user_profile_onboarding INCLUDING ALL);
		INSERT INTO user_profiles (user_id,id,name,created_at) VALUES (5,'default','New profile','2023-01-01Z');
		INSERT INTO user_history_hidden_items (user_id,profile_id,media_item_id,hidden_before)
		    VALUES (5,'default','removed','2024-08-01Z');
		INSERT INTO admin_playback_history
		    (session_id,user_id,profile_id,media_item_id,started_at,ended_at,measured,played_seconds,history_removed,media_file_id,play_method)
		    SELECT id,5,'default',item,started,started+interval '1 minute',true,seconds,id='remapped',1,'direct'
		    FROM (VALUES
				('prior local year','movie',timestamptz '2024-01-01 07:59Z',60),
				('removed','removed','2024-02-01Z',60),
				('remapped','movie','2024-03-01Z',60),
				('blocked library','mixed','2024-04-01Z',60),
				('age limit','adult','2024-05-01Z',60),
				('partial','movie','2024-06-01Z',20),
				('different item','short','2024-07-01Z',20)
		    ) s(id,item,started,seconds);
	`)
	if err != nil {
		t.Fatal(err)
	}
	const tz = "America/Los_Angeles"
	start := time.Date(2024, 12, 17, 8, 0, 0, 0, time.UTC)
	end := time.Date(2025, 1, 17, 8, 0, 0, 0, time.UTC)
	viewer := PersonalListViewer{UserID: 5, ProfileID: "default", Access: catalog.AccessFilter{DisabledLibraryIDs: []int{2}}}
	viewer.Access.MaxContentRating = "PG-13"
	check := func(now time.Time, year int, action string, server bool, want string) {
		t.Helper()
		got, err := svc.invitationAt(ctx, viewer, year, tz, action, server, now)
		if err != nil || got != want {
			t.Fatalf("at %v, year=%d, %s, server=%t: %q, %v, want %q", now, year, action, server, got, err, want)
		}
	}
	// A short start on each of two items does not qualify. An additional
	// sitting of the first item brings it to exactly 30 seconds.
	check(start, 2024, "claim", false, "hidden")
	if _, err := svc.Pool.Exec(ctx, `INSERT INTO admin_playback_history
		(session_id,user_id,profile_id,media_item_id,started_at,ended_at,measured,played_seconds,media_file_id,play_method)
		VALUES ('another sitting',5,'default','movie','2024-09-01Z','2024-09-01 00:01Z',true,10,1,'direct')`); err != nil {
		t.Fatal(err)
	}
	check(start.Add(-time.Second), 2024, "claim", false, "hidden")
	check(start, 2023, "claim", false, "hidden")
	check(start, 2024, "claim", false, "prompt")
	check(end.Add(-time.Second), 2024, "claim", false, "reminder")
	check(end, 2024, "claim", false, "hidden")
	viewer.Access.AllowedLibraryIDs = []int{}
	check(start, 2024, "claim", false, "hidden")
	viewer.Access.AllowedLibraryIDs = nil
	check(start, 2024, "dismiss", false, "hidden")
	check(start, 2024, "claim", false, "hidden")
	check(start.AddDate(-4, 0, 0), 2020, "claim", true, "hidden")
	check(start, 2024, "claim", true, "prompt")
	check(start, 2024, "claim", true, "reminder")

	// Opening the recap manually can dismiss the invitation on another
	// account with the same profile ID before any automatic prompt.
	viewer.UserID = 2
	check(start, 2024, "dismiss", false, "hidden")
	check(start, 2024, "claim", false, "hidden")
	viewer.UserID = 1
	type response struct {
		state string
		err   error
	}
	results := make(chan response, 4)
	for range cap(results) {
		go func() {
			state, err := svc.invitationAt(ctx, viewer, 2024, tz, "claim", false, start)
			results <- response{state, err}
		}()
	}
	prompts := 0
	for range cap(results) {
		res := <-results
		if res.err != nil {
			t.Error(res.err)
		}
		if res.state == "prompt" {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("concurrent prompt count = %d, want 1", prompts)
	}
	check(start.AddDate(1, 0, 0), 2025, "claim", false, "prompt")
	viewer.ProfileID = "other"
	check(start, 2024, "claim", false, "prompt")

	// Insights is also available to administrators with a SQLite user store.
	svc = &WrappedService{Pool: svc.Pool, Stores: testUserStoreProvider{store: newProfileTestStore(t)}}
	viewer.ProfileID = "profile-1"
	check(start, 2024, "claim", false, "hidden")
	check(start, 2024, "claim", true, "prompt")
	check(start, 2024, "dismiss", true, "hidden")
	check(start, 2024, "claim", true, "hidden")
	for _, bad := range []struct{ zone, action string }{{"Local", "claim"}, {tz, "skip"}} {
		if _, err := svc.invitationAt(ctx, viewer, 2024, bad.zone, bad.action, true, start); !errors.Is(err, ErrInvalidInsightsQuery) {
			t.Errorf("invalid invitation request: %v", err)
		}
	}
}
