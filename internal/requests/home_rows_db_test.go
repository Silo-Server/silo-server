package requests

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// requestsOnStore reports requests as on without touching the shared
// request_settings row other tests read.
type requestsOnStore struct{ *Repository }

func (requestsOnStore) GetSettings(context.Context) (Settings, error) {
	return Settings{RequestsEnabled: true}, nil
}

// newRequestRowsDB connects to the test database and seeds two accounts and a
// library, removing them and every row named with the returned prefix when the
// test ends.
func newRequestRowsDB(t *testing.T) (pool *pgxpool.Pool, prefix string, account, other, library int) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	prefix = fmt.Sprintf("reqrows-%d-", time.Now().UnixNano())
	for i, target := range []*int{&account, &other} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix+strconv.Itoa(i)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_requests WHERE id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = ANY($1)`, []int{account, other})
	})
	return pool, prefix, account, other, library
}

// Read the request back after each catalog change so the test covers both
// the stored fulfillment marker and the current library match.
func TestCompletedRequestAfterLibraryRemovalDatabase(t *testing.T) {
	pool, prefix, account, _, library := newRequestRowsDB(t)
	ctx := t.Context()
	repo := NewRepository(pool, nil)
	svc := NewService(requestsOnStore{repo}, nil,
		NewCatalogPresence(catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool)))
	id, contentID := prefix+"request", prefix+"movie"
	tmdbID := 1_500_000_000 + rand.IntN(100_000_000)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	addMovie := func() {
		t.Helper()
		exec(`INSERT INTO media_items (content_id, type, title, tmdb_id) VALUES ($1, 'movie', $1, $2)`, contentID, strconv.Itoa(tmdbID))
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, library)
	}
	check := func(stage string, want State, wasAvailable bool) {
		t.Helper()
		rows, err := svc.ListMine(ctx, Viewer{UserID: account, ProfileID: "p1"}, ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s: got %d requests, want 1", stage, len(rows))
		}
		if got := rows[0]; got.State() != want || got.WasAvailable != wasAvailable {
			t.Errorf("%s: got (%s, %t), want (%s, %t)", stage, got.State(), got.WasAvailable, want, wasAvailable)
		}
	}

	exec(`INSERT INTO media_requests (id, media_type, tmdb_id, title, status, completed_at, requested_by_user_id, requested_by_profile_id)
		VALUES ($1, 'movie', $2, $1, 'completed', now() - interval '31 days', $3, 'p1')`, id, tmdbID, account)
	check("waiting for first scan", StateProcessing, false)
	// The original notification migration marked historical completions
	// with their completion time, or now() if that time was missing.
	exec(`UPDATE media_requests SET fulfilled_notified_at = completed_at WHERE id = $1`, id)
	check("historical suppression stamp", StateProcessing, false)
	exec(`UPDATE media_requests SET completed_at = NULL, fulfilled_notified_at = now() WHERE id = $1`, id)
	check("historical suppression without completion time", StateProcessing, false)
	exec(`UPDATE media_requests SET completed_at = now() - interval '31 days', fulfilled_notified_at = now() WHERE id = $1`, id)
	check("previous notification after completion", StateProcessing, true)
	exec(`UPDATE media_requests SET fulfilled_notified_at = NULL WHERE id = $1`, id)
	// This import arrives after the notification poller's 30-day cutoff.
	addMovie()
	check("imported", StateAvailable, true)
	exec(`DELETE FROM media_items WHERE content_id = $1`, contentID)
	check("removed", StateProcessing, true)
	addMovie()
	check("restored", StateAvailable, true)
}

// Refresh can finish the last target between reconcile passes. Remove the
// media before a notification or request read can observe the match.
func TestDownloadRefreshRemembersLibraryMatchesDatabase(t *testing.T) {
	pool, prefix, account, _, _ := newRequestRowsDB(t)
	ctx := t.Context()
	repo := NewRepository(pool, nil)
	installation := 1
	fc := &fulfillContext{
		integrations: []Integration{{ID: "router", Enabled: true, InstallationID: &installation, CapabilityID: "check"}},
		features:     map[routerCapabilityKey]RouterFeatures{{installation, "check"}: {APIKeyOptional: true, ReportsDownloadProgress: true}},
	}
	for _, tc := range []struct {
		name      string
		mediaType MediaType
		seasons   []int
		stalled4K bool
		rawStatus string
		confirmed bool
	}{
		{"season", MediaTypeSeries, []int{1}, false, "imported", true},
		{"movie", MediaTypeMovie, []int{}, false, "imported", false},
		{"movie-with-confirmed-sibling", MediaTypeMovie, []int{}, true, "imported", true},
		{"movie-router-marker", MediaTypeMovie, []int{}, false, ExternalStatusPresenceConfirmed, false},
		{"whole-series-router-marker", MediaTypeSeries, []int{}, false, ExternalStatusPresenceConfirmed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := prefix + tc.name
			tmdbID := 1_500_000_000 + rand.IntN(100_000_000)
			if _, err := pool.Exec(ctx, `INSERT INTO media_requests
				(id, media_type, tmdb_id, title, status, seasons, requested_by_user_id, requested_by_profile_id)
				VALUES ($1, $2, $3, $1, 'downloading', $4, $5, 'p1')`, id, tc.mediaType, tmdbID, tc.seasons, account); err != nil {
				t.Fatal(err)
			}
			req, err := repo.GetRequest(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			target, err := repo.CreateTarget(ctx, Target{RequestID: id, Quality: Quality1080p, Status: StatusDownloading})
			if err != nil {
				t.Fatal(err)
			}
			target.IntegrationID, target.Download = "router", &DownloadProgress{}
			presence := &fakePresence{
				available: map[MediaType]map[int]bool{MediaTypeSeries: {tmdbID: len(tc.seasons) > 0}},
				seasons:   map[string]map[int]SeasonCounts{fakePresenceContentID(MediaTypeSeries, tmdbID): {1: {Aired: 2, Have: 2}}},
			}
			svc := NewService(requestsOnStore{repo}, nil, presence)
			svc.SetRouterProvider(&fakeRouterProvider{statuses: []RouterTargetStatus{{
				Quality: Quality1080p, Status: StatusCompleted, ExternalStatus: tc.rawStatus,
			}}})
			if tc.stalled4K {
				presence.available[MediaTypeMovie] = map[int]bool{tmdbID: true}
				stalled, err := repo.CreateTarget(ctx, Target{RequestID: id, Quality: Quality2160p, Status: StatusQueued})
				if err != nil {
					t.Fatal(err)
				}
				stalled.UpdatedAt = svc.now().Add(-2 * stalledTargetHorizon)
				next, retired, err := svc.retireStalledTargets(ctx, *req, []Target{stalled, target})
				if err != nil || !retired || next == nil || next.Status != StatusDownloading {
					t.Fatalf("retire 2160p = %v, %t, %v, want 1080p still downloading", next, retired, err)
				}
				if err := repo.MarkReconciled(ctx, id, true); err != nil {
					t.Fatal(err)
				}
			}
			change, _, err := svc.refreshRequestDownloads(ctx, ctx, fc, *req, []Target{target})
			if err != nil || change != reconcileCompleted {
				t.Fatalf("refresh = %v, %v, want completed", change, err)
			}
			presence.seasons = nil
			delete(presence.available, MediaTypeMovie)
			got, err := svc.GetRequest(ctx, Viewer{UserID: account, ProfileID: "p1"}, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != StatusCompleted || got.State() != StateProcessing || got.WasAvailable != tc.confirmed {
				t.Errorf("after refresh = (%s, %s, %t), want (completed, processing, %t)", got.Status, got.State(), got.WasAvailable, tc.confirmed)
			}
			for _, target := range got.Targets {
				if target.completedByPresence != (target.Quality == Quality2160p) {
					t.Errorf("unexpected completion source for %s: by presence = %t", target.Quality, target.completedByPresence)
				}
			}
		})
	}
}

// A retry after 4K is disabled can finish a season request without a
// new router call or library check. Only the surviving target can vouch
// for a match, and older servers accepted the router's word alone.
func TestSeasonRetryAfterDroppingFailedQualityDatabase(t *testing.T) {
	pool, prefix, account, _, _ := newRequestRowsDB(t)
	ctx := t.Context()
	repo := NewRepository(pool, nil)
	for _, verified := range []bool{false, true} {
		t.Run(fmt.Sprintf("verified=%t", verified), func(t *testing.T) {
			id := prefix + strconv.FormatBool(verified)
			tmdbID := 1_500_000_000 + rand.IntN(100_000_000)
			if _, err := pool.Exec(ctx, `INSERT INTO media_requests
				(id, media_type, tmdb_id, title, status, seasons, requested_by_user_id, requested_by_profile_id)
				VALUES ($1, 'series', $2, $1, 'approved', '{1}', $3, 'p1')`, id, tmdbID, account); err != nil {
				t.Fatal(err)
			}
			claim := func() *Request {
				t.Helper()
				req, ok, err := repo.ClaimSubmission(ctx, id, time.Minute)
				if err != nil || !ok {
					t.Fatalf("claim = %t, %v", ok, err)
				}
				return req
			}
			presence := &fakePresence{}
			svc := NewService(requestsOnStore{repo}, nil, presence)
			req := claim()
			var failed *Request
			var err error
			if verified {
				presence.available = map[MediaType]map[int]bool{MediaTypeSeries: {tmdbID: true}}
				presence.seasons = map[string]map[int]SeasonCounts{fakePresenceContentID(MediaTypeSeries, tmdbID): {1: {Aired: 2, Have: 2}}}
				failed, err = svc.recordTargets(ctx, *req, Viewer{}, submissionPlan{}, []RouterTarget{
					{Quality: Quality1080p, Status: StatusCompleted, ExternalStatus: "imported"},
					{Quality: Quality2160p, Status: StatusFailed},
				}, nil, nil, nil)
				presence.available, presence.seasons = nil, nil
			} else {
				// Seed the pre-#3676 result without running today's completion check.
				failed, err = repo.RecordSubmission(ctx, id, claimLease(*req), []Target{
					{Quality: Quality1080p, Status: StatusCompleted, ExternalStatus: "imported"},
					{Quality: Quality2160p, Status: StatusFailed},
				}, Viewer{})
			}
			if err != nil || failed.Outcome != OutcomeFailed {
				t.Fatalf("submission = %v, %v, want failed", failed, err)
			}
			if _, err := repo.ReopenFailed(ctx, id, Viewer{}); err != nil {
				t.Fatal(err)
			}
			_, done, err := svc.planSubmission(ctx, *claim(), Viewer{}, []Quality{Quality1080p}, true)
			if err != nil || done == nil || done.Status != StatusCompleted || done.WasAvailable != verified {
				t.Fatalf("retry = %+v, %v, want completed with was_available=%t", done, err, verified)
			}
		})
	}
}

// The request rows list the titles a profile requested that are in the
// library: not a sibling profile's on the same account, not another
// account's, not a request still waiting for the library or one that was
// declined, and each title once. Every account's row holds them all, also
// behind a backlog of newer pending requests and on a second page. A title matched by its TVDB ID
// is listed without the Home read writing the TMDB ID the request pages would
// backfill. An account without a profile, or a profile without an account,
// lists nothing.
func TestAvailableRequestedContentIDsDatabase(t *testing.T) {
	pool, prefix, account, other, library := newRequestRowsDB(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	// TMDB IDs no other test's titles use.
	base := 1_500_000_000 + rand.IntN(100_000_000)
	item := func(name, mediaType string, tmdbID, tvdbID int) string {
		t.Helper()
		id := prefix + name
		tmdb, tvdb := "", ""
		if tmdbID > 0 {
			tmdb = strconv.Itoa(tmdbID)
		}
		if tvdbID > 0 {
			tvdb = strconv.Itoa(tvdbID)
		}
		exec(`INSERT INTO media_items (content_id, type, title, tmdb_id, tvdb_id) VALUES ($1, $2, $1, $3, $4)`, id, mediaType, tmdb, tvdb)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		return id
	}
	age := 0
	request := func(name, mediaType string, tmdbID, tvdbID, userID int, profileID, status, outcome string) {
		t.Helper()
		age++ // each request is older than the one before it, all newer than other tests' rows
		var tvdb any
		if tvdbID > 0 {
			tvdb = tvdbID
		}
		exec(`INSERT INTO media_requests (id, media_type, tmdb_id, tvdb_id, title, status, outcome, requested_by_user_id, requested_by_profile_id, created_at)
			VALUES ($1, $2, $3, $4, $1, $5, $6, $7, $8, now() + interval '1 day' - make_interval(mins => $9))`,
			prefix+name, mediaType, tmdbID, tvdb, status, outcome, userID, profileID, age)
	}

	mine := item("mine", "movie", base+1, 0)
	sibling := item("sibling", "movie", base+2, 0)
	others := item("others", "movie", base+3, 0)
	declined := item("declined", "movie", base+4, 0)
	byTVDB := item("by-tvdb", "series", 0, base+5)
	repeated := item("repeated", "movie", base+6, 0)

	request("r-by-tvdb", "series", base+5, base+5, account, "p1", "completed", "active")
	request("r-repeated-new", "movie", base+6, 0, account, "p1", "completed", "active")
	request("r-mine", "movie", base+1, 0, account, "p1", "completed", "active")
	request("r-sibling", "movie", base+2, 0, account, "p2", "completed", "active")
	request("r-others", "movie", base+3, 0, other, "p1", "completed", "active")
	request("r-declined", "movie", base+4, 0, account, "p1", "pending", "declined")
	request("r-not-in-library", "movie", base+7, 0, account, "p1", "completed", "active")
	request("r-repeated-old", "movie", base+6, 0, account, "p1", "completed", "active")
	// Newer requests: a window's worth still waiting for approval, and more
	// than a page of completed ones whose titles never reached the library,
	// which push the rest onto a second page.
	exec(`INSERT INTO media_requests (id, media_type, tmdb_id, title, status, requested_by_user_id, requested_by_profile_id, created_at)
		SELECT $1 || 'backlog-' || n, 'movie', $2 + n, 'backlog', 'pending', $3, 'p1', now() + interval '2 days'
		FROM generate_series(1, $4) AS n`, prefix, base+1000, other, requestedRowWindow)
	exec(`INSERT INTO media_requests (id, media_type, tmdb_id, title, status, requested_by_user_id, requested_by_profile_id, created_at)
		SELECT $1 || 'missing-' || n, 'movie', $2 + n, 'missing', 'completed', $3, 'p1', now() + interval '2 days' - make_interval(secs => n)
		FROM generate_series(1, $4) AS n`, prefix, base+2000, other, maxRequestListLimit+50)

	svc := NewService(requestsOnStore{NewRepository(pool, nil)}, nil,
		NewCatalogPresence(catalog.NewItemRepository(pool), catalog.NewProviderIDRepository(pool)))

	got, err := svc.AvailableRequestedContentIDs(ctx, account, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{byTVDB, repeated, mine}; !slices.Equal(got, want) {
		t.Fatalf("profile's titles = %v, want %v", got, want)
	}

	everyone, err := svc.AvailableRequestedContentIDs(ctx, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{byTVDB, repeated, mine, sibling, others} {
		if !slices.Contains(everyone, id) {
			t.Errorf("every account's titles %v leave out %s", everyone, id)
		}
	}
	if slices.Contains(everyone, declined) {
		t.Errorf("every account's titles %v hold the declined request's %s", everyone, declined)
	}
	for _, half := range []struct {
		userID  int
		profile string
	}{{account, ""}, {0, "p1"}} {
		if ids, err := svc.AvailableRequestedContentIDs(ctx, half.userID, half.profile); err != nil || len(ids) != 0 {
			t.Errorf("account %d profile %q = %v, %v; want nothing", half.userID, half.profile, ids, err)
		}
	}

	var tmdb string
	if err := pool.QueryRow(ctx, `SELECT tmdb_id FROM media_items WHERE content_id = $1`, byTVDB).Scan(&tmdb); err != nil {
		t.Fatal(err)
	}
	if tmdb != "" {
		t.Errorf("the Home read wrote TMDB ID %q onto %s", tmdb, byTVDB)
	}
}
