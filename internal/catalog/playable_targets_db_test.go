package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestPlayableTargetResolverProfileStateAvailabilityAndAccess(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	id := func(name string) string { return fmt.Sprintf("play-target-%s-%d", name, suffix) }
	profileA, profileB := id("profile-a"), id("profile-b")
	movie, missingMovie := id("movie"), id("missing-movie")
	series, completedSeries, deniedSeries := id("series"), id("completed"), id("denied")
	season := id("season-1")
	special, episode1, episode2, uhdEpisode := id("special"), id("episode-1"), id("episode-2"), id("episode-4k")
	crossLibraryEpisode := id("cross-library-episode")
	completed1, completed2 := id("completed-1"), id("completed-2")
	deniedEpisode := id("denied-episode")

	var userID, allowedFolderID, deniedFolderID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, username, role, enabled)
		VALUES ($1, $1, 'user', TRUE)
		RETURNING id
	`, id("user")+"@example.invalid").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $3, 'A'), ($2, $3, 'B')
	`, profileA, profileB, userID); err != nil {
		t.Fatalf("seed profiles: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('mixed', $1, TRUE) RETURNING id`, id("allowed-folder")).Scan(&allowedFolderID); err != nil {
		t.Fatalf("seed allowed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, TRUE) RETURNING id`, id("denied-folder")).Scan(&deniedFolderID); err != nil {
		t.Fatalf("seed denied folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{movie, missingMovie, series, completedSeries, deniedSeries})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{allowedFolderID, deniedFolderID})
	})

	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'movie', 'Movie', 'matched', '{}'),
		       ($2, 'movie', 'Missing Movie', 'matched', '{}'),
		       ($3, 'series', 'Series', 'matched', '{}'),
		       ($4, 'series', 'Completed Series', 'matched', '{}'),
		       ($5, 'series', 'Denied Series', 'matched', '{}')
	`, movie, missingMovie, series, completedSeries, deniedSeries); err != nil {
		t.Fatalf("seed media items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO seasons (content_id, series_id, season_number, title)
		VALUES ($1, $2, 1, 'Season 1')
	`, season, series); err != nil {
		t.Fatalf("seed season: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $8, 0, 1, 'Special'),
		       ($2, $8, 1, 1, 'One'),
		       ($3, $8, 1, 2, 'Two'),
		       ($4, $9, 1, 1, 'Completed One'),
		       ($5, $9, 1, 2, 'Completed Two'),
		       ($6, $10, 1, 1, 'Denied'),
		       ($7, $8, 1, 3, 'Unavailable'),
		       ($11, $8, 1, 0, 'Other Library')
	`, special, episode1, episode2, completed1, completed2, deniedEpisode, id("unavailable-episode"), series, completedSeries, deniedSeries, crossLibraryEpisode); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}
	seedFile := func(contentID, episodeID string, folderID int, missing bool) {
		var missingSince *time.Time
		if missing {
			value := time.Now().UTC()
			missingSince = &value
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, missing_since)
			VALUES ($1, $2, $3, $4, $5)
		`, nilIfBlank(contentID), nilIfBlank(episodeID), folderID, id("file-"+contentID+episodeID)+".mkv", missingSince); err != nil {
			t.Fatalf("seed file for %s%s: %v", contentID, episodeID, err)
		}
	}
	seedFile(movie, "", allowedFolderID, false)
	if _, err := pool.Exec(ctx, `UPDATE media_files SET resolution = '2160p' WHERE content_id = $1`, movie); err != nil {
		t.Fatalf("mark movie as 4K: %v", err)
	}
	seedFile(missingMovie, "", allowedFolderID, true)
	for _, episodeID := range []string{special, episode1, episode2, completed1, completed2} {
		seedFile("", episodeID, allowedFolderID, false)
	}
	seedFile("", deniedEpisode, deniedFolderID, false)
	seedFile("", crossLibraryEpisode, deniedFolderID, false)
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $2, 1, 4, 'Four Kay Only')
	`, uhdEpisode, series); err != nil {
		t.Fatalf("seed 4K episode: %v", err)
	}
	seedFile("", uhdEpisode, allowedFolderID, false)
	if _, err := pool.Exec(ctx, `UPDATE media_files SET resolution = '2160p' WHERE episode_id = $1`, uhdEpisode); err != nil {
		t.Fatalf("mark episode as 4K: %v", err)
	}

	base := time.Now().UTC().Add(-time.Hour)
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ($1, $2, $3, 0, 1200, TRUE, $8),
		       ($1, $2, $4, 300, 1200, FALSE, $9),
		       ($1, $2, $5, 0, 1200, TRUE, $8),
		       ($1, $2, $6, 0, 1200, TRUE, $8),
		       ($1, $7, $3, 200, 1200, FALSE, $10),
		       ($1, $2, $11, 500, 1200, FALSE, $12)
	`, userID, profileA, episode1, episode2, completed1, completed2, profileB, base, base.Add(time.Minute), base.Add(2*time.Minute), crossLibraryEpisode, base.Add(3*time.Minute)); err != nil {
		t.Fatalf("seed progress: %v", err)
	}

	inputs := []PlayableTargetInput{
		{ContentID: movie, Type: "movie"},
		{ContentID: missingMovie, Type: "movie"},
		{ContentID: episode1, Type: "episode"},
		{ContentID: series, Type: "series"},
		{ContentID: completedSeries, Type: "series"},
		{ContentID: season, Type: "season"},
		{ContentID: deniedSeries, Type: "series"},
	}
	resolver := NewPlayableTargetResolver(pool)
	postgresProgressStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("create postgres progress store: %v", err)
	}
	progressStore := &recordingProgressStore{delegate: postgresProgressStore}
	// Exercise the backend-neutral reader and the SQL winner path against
	// the same committed rows for every PostgreSQL fixture and access case,
	// seasons included.
	resolveTargets := func(ctx context.Context, query PlayableTargetQuery) (map[string]PlayableTarget, error) {
		got, err := resolver.ResolveTargets(ctx, query)
		if err != nil {
			return got, err
		}
		if store, ok := query.ProgressStore.(*recordingProgressStore); ok && store.delegate == postgresProgressStore {
			query.ProgressStore = postgresProgressStore
			fast, err := resolver.ResolveTargets(ctx, query)
			if err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(fast, got) {
				t.Fatalf("SQL winners = %#v, generic targets = %#v for %+v", fast, got, query.Items)
			}
		}
		return got, nil
	}
	resolve := func(ctx context.Context, query PlayableTargetQuery) (map[string]string, error) {
		got, err := resolveTargets(ctx, query)
		if err != nil {
			return nil, err
		}
		return PlayableTargetIDs(got), nil
	}
	targetsA, err := resolve(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileA, Items: inputs,
		Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
	})
	if err != nil {
		t.Fatalf("resolve profile A: %v", err)
	}
	// Results are keyed by PlayableTargetInput.Key, not by content ID, so two
	// cards showing the same item can resolve to different targets.
	wantA := map[string]string{
		PlayableTargetInput{ContentID: movie, Type: "movie"}.Key():            movie,
		PlayableTargetInput{ContentID: episode1, Type: "episode"}.Key():       episode1,
		PlayableTargetInput{ContentID: series, Type: "series"}.Key():          episode2,
		PlayableTargetInput{ContentID: completedSeries, Type: "series"}.Key(): completed1,
		PlayableTargetInput{ContentID: season, Type: "season"}.Key():          episode2,
	}
	if !reflect.DeepEqual(targetsA, wantA) {
		t.Fatalf("profile A targets = %#v, want %#v", targetsA, wantA)
	}
	// An episode target carries its season; a movie target has none.
	seasonsA, err := resolveTargets(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileA, Items: inputs,
		Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
	})
	if err != nil {
		t.Fatalf("resolve profile A seasons: %v", err)
	}
	for _, input := range inputs {
		target, ok := seasonsA[input.Key()]
		if !ok {
			continue
		}
		var want *int
		if input.Type != "movie" {
			want = intPtr(1)
		}
		if !reflect.DeepEqual(target.SeasonNumber, want) {
			t.Fatalf("%s %s season = %v, want %v", input.Type, input.ContentID, target.SeasonNumber, want)
		}
	}
	specialInput := PlayableTargetInput{ContentID: series, Type: "series", PreferredContentID: special}
	specialTarget, err := resolveTargets(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileA, Items: []PlayableTargetInput{specialInput},
		Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
	})
	if got := specialTarget[specialInput.Key()]; err != nil || got.ContentID != special || got.SeasonNumber == nil || *got.SeasonNumber != 0 {
		t.Fatalf("special target = %+v, err %v; want %s in season 0", got, err, special)
	}
	if slices.Contains(progressStore.ids, movie) || !slices.Contains(progressStore.ids, episode1) {
		t.Fatalf("progress lookup should omit leaf-only movies but retain episodes shared with series: %v", progressStore.ids)
	}

	t.Run("leaf cards do not query progress", func(t *testing.T) {
		store := &recordingProgressStore{delegate: postgresProgressStore}
		_, err := resolve(t.Context(), PlayableTargetQuery{
			UserID: userID, ProfileID: profileA,
			Items:  []PlayableTargetInput{{ContentID: movie, Type: "movie"}, {ContentID: episode1, Type: "episode"}},
			Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(store.batchSizes) != 0 {
			t.Fatalf("leaf-only progress queries = %v, want none", store.batchSizes)
		}
	})

	cappedInput := PlayableTargetInput{ContentID: movie, Type: "movie"}
	qualityCapped, err := resolve(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileA,
		Items:         []PlayableTargetInput{cappedInput},
		Access:        AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}, MaxPlaybackQuality: "1080p"},
		ProgressStore: progressStore,
	})
	if err != nil || qualityCapped[cappedInput.Key()] != "" {
		t.Fatalf("quality-capped target = %#v, err %v; want no 4K movie target", qualityCapped, err)
	}

	// A card's anchor hint (for example the episode a recently-added event is
	// about) is profile-independent and may come from a shared cache, so it is
	// honored only when it clears the same per-profile file conditions as any
	// other candidate.
	for name, tc := range map[string]struct {
		hint    string
		access  AccessFilter
		want    string
		wantMsg string
	}{
		"available hint wins over progress ranking": {
			hint:   uhdEpisode,
			access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}},
			want:   uhdEpisode,
		},
		"hint above the quality ceiling falls back": {
			hint:   uhdEpisode,
			access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}, MaxPlaybackQuality: "1080p"},
			want:   episode2,
		},
		"hint outside the card falls back": {
			hint:   deniedEpisode,
			access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}},
			want:   episode2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			progressStore.batchSizes = nil
			input := PlayableTargetInput{ContentID: series, Type: "series", PreferredContentID: tc.hint}
			targets, err := resolve(ctx, PlayableTargetQuery{
				UserID: userID, ProfileID: profileA,
				Items:         []PlayableTargetInput{input},
				Access:        tc.access,
				ProgressStore: progressStore,
			})
			if err != nil || targets[input.Key()] != tc.want {
				t.Fatalf("hinted target = %#v, err %v; want %s", targets, err, tc.want)
			}
			if tc.want == tc.hint && len(progressStore.batchSizes) != 0 {
				t.Fatalf("validated hint issued progress queries: %v", progressStore.batchSizes)
			}
		})
	}

	// Recently-added TV renders one card per scan-run event, so the same series
	// can appear twice with different anchors in a single page. Each card must
	// keep its own target instead of both collapsing onto the first one.
	t.Run("repeated cards for one series keep separate hints", func(t *testing.T) {
		first := PlayableTargetInput{ContentID: series, Type: "series", PreferredContentID: episode1}
		second := PlayableTargetInput{ContentID: series, Type: "series", PreferredContentID: episode2}
		targets, err := resolve(ctx, PlayableTargetQuery{
			UserID: userID, ProfileID: profileA,
			Items:         []PlayableTargetInput{first, second},
			Access:        AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}},
			ProgressStore: progressStore,
		})
		if err != nil {
			t.Fatalf("resolve repeated series cards: %v", err)
		}
		if targets[first.Key()] != episode1 || targets[second.Key()] != episode2 {
			t.Fatalf("repeated series targets = %#v; want %s and %s", targets, episode1, episode2)
		}
	})

	libraryScopedInput := PlayableTargetInput{ContentID: series, Type: "series"}
	libraryScoped, err := resolve(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileA,
		Items:         []PlayableTargetInput{libraryScopedInput},
		LibraryIDs:    []int{allowedFolderID},
		ProgressStore: progressStore,
	})
	if err != nil || libraryScoped[libraryScopedInput.Key()] != episode2 {
		t.Fatalf("library-scoped target = %#v, err %v; want in-library episode %s", libraryScoped, err, episode2)
	}

	seriesInput := PlayableTargetInput{ContentID: series, Type: "series"}
	targetsB, err := resolve(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: profileB,
		Items:  []PlayableTargetInput{seriesInput},
		Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
	})
	if err != nil || targetsB[seriesInput.Key()] != episode1 {
		t.Fatalf("profile B target = %#v, err %v; want resumable %s", targetsB, err, episode1)
	}

	untouched, err := resolve(ctx, PlayableTargetQuery{
		UserID: userID, ProfileID: id("no-progress"),
		Items:  []PlayableTargetInput{seriesInput},
		Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
	})
	if err != nil || untouched[seriesInput.Key()] != episode1 {
		t.Fatalf("untouched target = %#v, err %v; want regular season before special %s", untouched, err, episode1)
	}

	for name, input := range map[string]PlayableTargetInput{
		"explicit season identity": {ContentID: season, Type: "season", SeriesID: series, SeasonNumber: intPtr(1)},
		"stale explicit hints":     {ContentID: season, Type: "season", SeriesID: "wrong-series", SeasonNumber: intPtr(99)},
	} {
		t.Run(name, func(t *testing.T) {
			targets, err := resolve(ctx, PlayableTargetQuery{
				UserID: userID, ProfileID: profileA, Items: []PlayableTargetInput{input},
				Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
			})
			if err != nil || targets[input.Key()] != episode2 {
				t.Fatalf("season target = %#v, err %v; want %s", targets, err, episode2)
			}
		})
	}

	t.Run("conflicting valid season identities keep global episode tie order", func(t *testing.T) {
		input := PlayableTargetInput{ContentID: season, Type: "season", SeriesID: completedSeries, SeasonNumber: new(1)}
		got, err := resolve(t.Context(), PlayableTargetQuery{
			UserID: userID, ProfileID: id("no-progress"), Items: []PlayableTargetInput{input},
			Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore,
		})
		if err != nil || got[input.Key()] != completed1 {
			t.Fatalf("conflicting season target = %#v, err %v; want global first episode %s", got, err, completed1)
		}
	})

	t.Run("progress timestamp precision and hidden rows", func(t *testing.T) {
		stamp := time.Now().UTC().Truncate(time.Second)
		if _, err := pool.Exec(t.Context(), `UPDATE user_watch_progress
			SET completed = FALSE, position_seconds = 300,
			updated_at = CASE WHEN media_item_id = $3 THEN $5::timestamptz ELSE $6::timestamptz END
			WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($4::text[])`,
			userID, profileA, episode1, []string{episode1, episode2}, stamp.Add(100*time.Millisecond), stamp.Add(900*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		query := PlayableTargetQuery{UserID: userID, ProfileID: profileA,
			Items:  []PlayableTargetInput{seriesInput},
			Access: AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}}, ProgressStore: progressStore}
		check := func(want string) {
			t.Helper()
			got, err := resolve(t.Context(), query)
			if err != nil || got[seriesInput.Key()] != want {
				t.Fatalf("target = %#v, err %v; want %s", got, err, want)
			}
		}
		check(episode1) // Both serialized timestamps tie at the same second.
		for _, hidden := range []struct{ id, want string }{{episode1, episode2}, {episode2, episode1}} {
			if _, err := pool.Exec(t.Context(), `INSERT INTO user_history_hidden_items
				(user_id, profile_id, media_item_id, hidden_before, updated_at)
				VALUES ($1, $2, $3, $4, $4)`, userID, profileA, hidden.id, stamp.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			check(hidden.want)
		}
		if _, err := pool.Exec(t.Context(), `INSERT INTO user_history_hidden_items
			(user_id, profile_id, media_item_id, hidden_before, updated_at)
			VALUES ($1, $2, $3, $4, $4)`, userID, profileA, completed2, stamp.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		completedInput := PlayableTargetInput{ContentID: completedSeries, Type: "series"}
		query.Items = []PlayableTargetInput{completedInput}
		got, err := resolve(t.Context(), query)
		if err != nil || got[completedInput.Key()] != completed2 {
			t.Fatalf("hidden completed target = %#v, err %v; want %s", got, err, completed2)
		}
	})

	t.Run("sqlite progress backend", func(t *testing.T) {
		db, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite user store: %v", err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Errorf("close sqlite user store: %v", err)
			}
		})
		if err := userdb.InitSchema(db); err != nil {
			t.Fatalf("initialize sqlite user store: %v", err)
		}
		sqliteStore := userdb.NewSQLiteUserStore(db)
		if err := sqliteStore.CreateProfile(ctx, userstore.Profile{ID: profileA, Name: "A"}); err != nil {
			t.Fatalf("create sqlite profile: %v", err)
		}
		if err := sqliteStore.SetProgressAt(ctx, profileA, episode1, 400, 1200, false, time.Now().UTC()); err != nil {
			t.Fatalf("seed sqlite progress: %v", err)
		}

		targets, err := resolve(ctx, PlayableTargetQuery{
			UserID: userID, ProfileID: profileA,
			Items:         []PlayableTargetInput{seriesInput},
			Access:        AccessFilter{AllowedLibraryIDs: []int{allowedFolderID}},
			ProgressStore: sqliteStore,
		})
		if err != nil || targets[seriesInput.Key()] != episode1 {
			t.Fatalf("sqlite-backed target = %#v, err %v; want resumable %s", targets, err, episode1)
		}
	})
}

// A winner deep into a long series must remain reachable while PostgreSQL
// returns one row per card. Compare against the uncapped generic fallback.
func TestPlayableTargetResolverResumesDeepInsideLongSeries(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	const episodeCount = 4200
	const inProgressEpisode = 4000

	ctx := t.Context()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection, so the repeated resolve below reuses its prepared statements.
	cfg.MaxConns = 1
	trace := tracePlayableTargets(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	series := fmt.Sprintf("deep-series-%d", suffix)
	episodeID := func(number int) string { return fmt.Sprintf("deep-episode-%d-%d", suffix, number) }
	profileID := fmt.Sprintf("deep-profile-%d", suffix)

	var userID, folderID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, username, role, enabled)
		VALUES ($1, $1, 'user', TRUE)
		RETURNING id
	`, fmt.Sprintf("deep-%d@example.invalid", suffix)).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, TRUE) RETURNING id`, series).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		// Delete the fixture in batches so statement triggers run once per
		// table instead of once for each cascaded episode or file deletion.
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE series_id = $1`, series)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, series)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Deep')`, profileID, userID); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'series', 'Very Long Runner', 'matched', '{}')
	`, series); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		SELECT format('deep-episode-%s-%s', $1::text, g), $2, 1, g, 'Episode ' || g
		FROM generate_series(1, $3) g
	`, fmt.Sprintf("%d", suffix), series, episodeCount); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (episode_id, media_folder_id, file_path)
		SELECT format('deep-episode-%s-%s', $1::text, g), $2, format('/deep/%s-%s.mkv', $1::text, g)
		FROM generate_series(1, $3) g
	`, fmt.Sprintf("%d", suffix), folderID, episodeCount); err != nil {
		t.Fatalf("seed files: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
		VALUES ($1, $2, $3, 600, 1200, FALSE, NOW())
	`, userID, profileID, episodeID(inProgressEpisode)); err != nil {
		t.Fatalf("seed deep progress: %v", err)
	}

	// Refresh bulk-load statistics so stale estimates do not cause quadratic candidate scans.
	if _, err := pool.Exec(ctx, `ANALYZE episodes, media_files`); err != nil {
		t.Fatalf("analyze long-series fixtures: %v", err)
	}

	progressStore, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("create progress store: %v", err)
	}
	input := PlayableTargetInput{ContentID: series, Type: "series"}
	resolver := NewPlayableTargetResolver(pool)
	query := PlayableTargetQuery{
		UserID: userID, ProfileID: profileID,
		Items:         []PlayableTargetInput{input},
		Access:        AccessFilter{AllowedLibraryIDs: []int{folderID}},
		ProgressStore: progressStore,
	}
	trace.rows.Store(0)
	trace.queries.Store(0)
	targets, err := resolver.Resolve(ctx, query)
	if err != nil {
		t.Fatalf("resolve long series: %v", err)
	}
	if got := targets[input.Key()]; got != episodeID(inProgressEpisode) {
		t.Fatalf("long-series target = %q, want the in-progress episode %q", got, episodeID(inProgressEpisode))
	}
	if rows, queries := trace.rows.Load(), trace.queries.Load(); rows != 1 || queries != 1 {
		t.Fatalf("SQL winner read %d rows in %d queries, want one row in one query", rows, queries)
	}
	// The connection has now prepared the statements, so a repeat must reach
	// PostgreSQL in one write: the JIT guard rides in the same round trip.
	trace.writes.Store(0)
	if _, err := resolver.Resolve(ctx, query); err != nil {
		t.Fatalf("resolve long series again: %v", err)
	}
	if writes := trace.writes.Load(); writes != 1 {
		t.Fatalf("SQL winner took %d round trips on a warm connection, want 1", writes)
	}
	trace.rows.Store(0)
	trace.queries.Store(0)
	query.ProgressStore = &recordingProgressStore{delegate: progressStore}
	generic, err := resolver.Resolve(ctx, query)
	if err != nil || !reflect.DeepEqual(targets, generic) {
		t.Fatalf("generic targets = %#v, err %v; SQL winners = %#v", generic, err, targets)
	}
	if rows := trace.rows.Load(); rows < episodeCount {
		t.Fatalf("generic comparison read %d rows, want at least %d uncapped candidates", rows, episodeCount)
	}
	t.Logf("generic read %d rows in %d queries; SQL winner read one row in one query", trace.rows.Load(), trace.queries.Load())
}

// A failed target read must return its error and leave the connection usable,
// so the pool reuses it instead of opening another.
func TestPlayableTargetQueryFailureKeepsConnection(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	resolver := NewPlayableTargetResolver(pool)
	errScan := errors.New("scan failed")
	for name, failure := range map[string]struct {
		query string
		scan  func(pgx.Rows) error
		want  func(error) bool
	}{
		"statement": {
			query: "SELECT 1 / $1::integer",
			scan:  func(pgx.Rows) error { return nil },
			want: func(err error) bool {
				var pgErr *pgconn.PgError
				return errors.As(err, &pgErr) && pgErr.Code == "22012"
			},
		},
		"scan": {
			query: "SELECT $1::integer",
			scan:  func(pgx.Rows) error { return errScan },
			want:  func(err error) bool { return errors.Is(err, errScan) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := pool.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}
			opened := pool.Stat().NewConnsCount()
			if err := resolver.queryPlayableTargets(t.Context(), failure.query, []any{0}, failure.scan); !failure.want(err) {
				t.Fatalf("queryPlayableTargets error = %v", err)
			}
			if err := pool.Ping(t.Context()); err != nil {
				t.Fatalf("ping after failure: %v", err)
			}
			if reopened := pool.Stat().NewConnsCount() - opened; reopened != 0 {
				t.Fatalf("pool opened %d connections after the failure, want its connection reused", reopened)
			}
		})
	}
}

func nilIfBlank(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// Counts rows crossing the database boundary, including generic progress
// batches, the SELECTs returning them, sent alone or in a batch, and the
// writes to the server, one per round trip once statements are prepared.
type playableTargetQueryTrace struct {
	rows    atomic.Int64
	queries atomic.Int64
	writes  atomic.Int64
}

// tracePlayableTargets installs trace on cfg, including its socket writes.
func tracePlayableTargets(cfg *pgxpool.Config) *playableTargetQueryTrace {
	trace := &playableTargetQueryTrace{}
	cfg.ConnConfig.Tracer = trace
	countServerWrites(cfg, &trace.writes)
	return trace
}

// countServerWrites counts the writes cfg's connections make to the server:
// one per round trip once a connection has prepared its statements.
func countServerWrites(cfg *pgxpool.Config, writes *atomic.Int64) {
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &writeCountingConn{Conn: conn, writes: writes}, nil
	}
}

func (q *playableTargetQueryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (q *playableTargetQueryTrace) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	q.count(data.CommandTag)
}

func (*playableTargetQueryTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (q *playableTargetQueryTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	q.count(data.CommandTag)
}

func (*playableTargetQueryTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (q *playableTargetQueryTrace) count(tag pgconn.CommandTag) {
	if tag.Select() {
		q.rows.Add(tag.RowsAffected())
		q.queries.Add(1)
	}
}

type writeCountingConn struct {
	net.Conn
	writes *atomic.Int64
}

func (c *writeCountingConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(b)
}

func TestPlayableTargetsRewatchPostgres(t *testing.T) {
	ctx := t.Context()
	f := newNextUpSpecialsFixture(t)
	series := f.prefix + "-series"
	ep1 := series + "-s01e01"
	ep2 := series + "-s01e02"
	ep3 := series + "-s01e03"
	sp1 := series + "-s00e01"
	seasonID := series + "-S01"

	f.exec(t, `INSERT INTO media_items (content_id,type,title) VALUES ($1,'series',$1)`, series)
	f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,0,1,$1)`, sp1, series)
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, sp1, f.folder, "/"+sp1)
	for n, id := range []string{ep1, ep2, ep3} {
		f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,1,$3,$1)`, id, series, n+1)
		f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, id, f.folder, "/"+id)
	}

	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{ep1, ep2, ep3} {
		at := base.Add(time.Duration(i) * time.Hour)
		f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,0,true,$4)`,
			f.userID, f.profileID, id, at)
		f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,'playback')`,
			fmt.Sprintf("%s-init-%d", f.prefix, i), f.userID, f.profileID, id, at)
	}

	progressStore, err := pgstore.NewPostgresProvider(f.pool).ForUser(ctx, f.userID)
	if err != nil {
		t.Fatalf("create progress store: %v", err)
	}
	generalStore := generalPathProgressStore{delegate: progressStore}
	resolver := NewPlayableTargetResolver(f.pool)
	seasonNum := 1
	seriesInput := PlayableTargetInput{ContentID: series, Type: "series"}
	seasonInput := PlayableTargetInput{ContentID: seasonID, Type: "season", SeriesID: series, SeasonNumber: &seasonNum}

	resolveBoth := func(enableRewatching bool, label, wantSeries, wantSeason string) {
		t.Helper()
		for _, path := range []struct {
			name  string
			store PlayableTargetProgressStore
		}{
			{"postgres", progressStore},
			{"general", generalStore},
		} {
			targets, err := resolver.Resolve(ctx, PlayableTargetQuery{
				UserID:           f.userID,
				ProfileID:        f.profileID,
				Access:           AccessFilter{AllowedLibraryIDs: []int{f.folder}},
				Items:            []PlayableTargetInput{seriesInput, seasonInput},
				ProgressStore:    path.store,
				EnableRewatching: enableRewatching,
			})
			if err != nil {
				t.Fatalf("%s (%s, rewatch=%v): %v", label, path.name, enableRewatching, err)
			}
			if targets[seriesInput.Key()] != wantSeries || targets[seasonInput.Key()] != wantSeason {
				t.Fatalf("%s (%s, rewatch=%v): series=%q season=%q, want series=%q season=%q",
					label, path.name, enableRewatching, targets[seriesInput.Key()], targets[seasonInput.Key()], wantSeries, wantSeason)
			}
		}
	}

	// Simulate ClearResumePosition on E1 without a rewatch completion:
	// series falls back to unwatched special S00E01, season falls back to S01E01.
	f.exec(t, `UPDATE user_watch_progress SET updated_at = $4 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep1, base.Add(24*time.Hour))
	resolveBoth(true, "after ClearResumePosition", sp1, ep1)

	// Real playback rewatch of E1:
	// EnableRewatching=false keeps unwatched special S00E01 / S01E01;
	// EnableRewatching=true advances both series and season to S01E02 (not S00E01).
	rewatchAt := base.Add(48 * time.Hour)
	f.exec(t, `UPDATE user_watch_progress SET updated_at = $4, position_seconds = 0 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep1, rewatchAt)
	f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,'playback')`,
		f.prefix+"-rewatch-1", f.userID, f.profileID, ep1, rewatchAt)
	resolveBoth(false, "EnableRewatching=false", sp1, ep1)
	resolveBoth(true, "EnableRewatching=true after E1 rewatch", ep2, ep2)

	// Mid-episode rewatch of E2 -> EnableRewatching=true resumes E2.
	f.exec(t, `UPDATE user_watch_progress SET position_seconds = 300, updated_at = $4 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep2, rewatchAt.Add(10*time.Minute))
	resolveBoth(true, "mid-rewatch E2", ep2, ep2)

	// Stale paused rewatch on E1 superseded by newer rewatch completion of E2 -> advances to E3 (both paths).
	f.exec(t, `UPDATE user_watch_progress SET position_seconds = 200, updated_at = $4 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep1, rewatchAt.Add(20*time.Minute))
	e2RewatchAt := rewatchAt.Add(30 * time.Minute)
	f.exec(t, `UPDATE user_watch_progress SET position_seconds = 0, updated_at = $4 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep2, e2RewatchAt)
	f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,'playback')`,
		f.prefix+"-rewatch-2", f.userID, f.profileID, ep2, e2RewatchAt)
	resolveBoth(true, "stale E1 resume superseded by E2 rewatch", ep3, ep3)

	// Missing anchor file: lose E2's file (with E1 resume cleared) -> both postgres and general agree
	// (E1 was itself rewatched at rewatchAt > E3's initial watch, so both advance to E3; then removing
	// E1's rewatch history leaves only E2 rewatched, and both fall back to sp1 / ep1).
	f.exec(t, `UPDATE user_watch_progress SET position_seconds = 0 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`,
		f.userID, f.profileID, ep1)
	f.exec(t, `UPDATE media_files SET missing_since = NOW() WHERE episode_id = $1`, ep2)
	resolveBoth(true, "anchor E2 file missing with prior E1 rewatch", ep3, ep3)
	f.exec(t, `DELETE FROM user_watch_history WHERE id = $1`, f.prefix+"-rewatch-1")
	resolveBoth(true, "anchor E2 file missing without prior E1 rewatch", sp1, ep1)
	assertSpecialsOnlyFallbackRewatch(t, f, series, sp1, ep1, ep3, base, resolveBoth)
}

func assertSpecialsOnlyFallbackRewatch(
	t *testing.T,
	f nextUpSpecialsFixture,
	series, sp1, ep1, ep3 string,
	base time.Time,
	resolveBoth func(enableRewatching bool, label, wantSeries, wantSeason string),
) {
	t.Helper()
	// All regular episodes lose files while two specials remain playable and S00E01 is rewatched -> both paths advance to S00E02.
	sp2 := series + "-s00e02"
	f.exec(t, `INSERT INTO episodes (content_id,series_id,season_number,episode_number,title) VALUES ($1,$2,0,2,$1)`, sp2, series)
	f.exec(t, `INSERT INTO media_files (episode_id,media_folder_id,file_path) VALUES ($1,$2,$3)`, sp2, f.folder, "/"+sp2)
	f.exec(t, `UPDATE media_files SET missing_since = NOW() WHERE episode_id IN ($1, $2)`, ep1, ep3)
	for i, sp := range []string{sp1, sp2} {
		at := base.Add(time.Duration(i) * time.Hour)
		f.exec(t, `INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,completed,updated_at) VALUES ($1,$2,$3,0,true,$4)`, f.userID, f.profileID, sp, at)
		f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,'playback')`,
			fmt.Sprintf("%s-sp-init-%d", f.prefix, i), f.userID, f.profileID, sp, at)
	}
	spRewatchAt := base.Add(72 * time.Hour)
	f.exec(t, `UPDATE user_watch_progress SET updated_at = $4 WHERE user_id=$1 AND profile_id=$2 AND media_item_id=$3`, f.userID, f.profileID, sp1, spRewatchAt)
	f.exec(t, `INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,watched_at,duration_seconds,completed,source) VALUES ($1,$2,$3,$4,$5,1800,true,'playback')`,
		f.prefix+"-sp-rewatch-1", f.userID, f.profileID, sp1, spRewatchAt)
	resolveBoth(true, "only specials playable after regular files missing", sp2, "")
}
