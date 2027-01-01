package requests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/requests/titlelock"
)

// lifecycleTestRepository gives each test its own schema holding copies of the
// migrated request tables, so the guarded writes run against the real columns
// and constraints without touching shared rows.
func lifecycleTestRepository(t *testing.T) (*Repository, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("request_lifecycle_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(t.Context(), `CREATE SCHEMA `+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+quoted+` CASCADE`) })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, table := range []string{"media_requests", "media_request_events", "media_request_targets", "request_integrations", "request_routing", "media_request_follows", "watchlist_title_aliases"} {
		if _, err = pool.Exec(t.Context(), `CREATE TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL)`); err != nil {
			t.Fatalf("copy %s: %v", table, err)
		}
	}
	return NewRepository(pool, nil), pool
}

func insertLifecycleRequest(t *testing.T, repo *Repository, id string, userID, tmdbID int, status Status) *Request {
	t.Helper()
	req, err := repo.CreateRequest(t.Context(), CreateRequestRecord{
		ID:        id,
		Input:     CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: tmdbID, Title: "Title " + id},
		Status:    status,
		Outcome:   OutcomeActive,
		Requester: Viewer{UserID: userID, ProfileID: "profile"},
	})
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return req
}

func completedDownloadService(t *testing.T) (*Repository, *pgxpool.Pool, *Service, CreateRequestInput) {
	t.Helper()
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	for _, table := range []string{"request_settings", "request_user_limits"} {
		if _, err := pool.Exec(ctx, `CREATE TABLE `+table+` (LIKE public.`+table+` INCLUDING ALL)`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.UpdateSettings(ctx, Settings{RequestsEnabled: true, GlobalMaxRequests: 5}); err != nil {
		t.Fatal(err)
	}
	const tmdbID = 550
	client := &fakeTMDBClient{
		detail: &tmdb.MediaDetail{ID: tmdbID, MediaType: "movie", Title: "Scan fixture"},
		page:   &tmdb.MediaPage{Results: []tmdb.MediaResult{{ID: tmdbID, MediaType: "movie", Title: "Scan fixture"}}},
	}
	svc := NewService(repo, client, &fakePresence{})
	svc.SetUserRepository(requestUserRepo{})
	input := CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: tmdbID, Title: "Scan fixture"}

	insertLifecycleRequest(t, repo, "original", 1, tmdbID, StatusDownloading)
	var targetID int64
	if err := pool.QueryRow(ctx, `INSERT INTO media_request_targets (request_id, quality, status)
		VALUES ('original', '1080p', 'downloading') RETURNING id`).Scan(&targetID); err != nil {
		t.Fatal(err)
	}
	completed, err := repo.UpdateTargetStatus(ctx, targetID, StatusCompleted, "", "", "", Viewer{})
	if err != nil || completed.Status != StatusCompleted {
		t.Fatalf("download completion = %+v, err = %v", completed, err)
	}
	return repo, pool, svc, input
}

func TestRequestDuringLibraryScanDatabase(t *testing.T) {
	repo, pool, svc, input := completedDownloadService(t)
	ctx := t.Context()
	viewer := testViewer(2)
	tmdbID := input.TMDBID
	detail, err := svc.GetDetail(ctx, viewer, MediaTypeMovie, tmdbID)
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.Search(ctx, viewer, "Scan fixture", MediaTypeMovie, 1)
	if err != nil || len(page.Results) != 1 {
		t.Fatalf("search = %+v, err = %v", page, err)
	}
	watchlist, err := svc.WatchlistRequestStates(ctx, viewer, []WatchlistTitle{{MediaType: MediaTypeMovie, TMDBID: tmdbID}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := svc.CreateRequest(ctx, viewer, input)
	used, countErr := repo.CountUserRequestsSince(ctx, viewer.UserID, time.Now().Add(-time.Hour))
	if countErr != nil {
		t.Fatal(countErr)
	}
	t.Logf("after download, before scan: detail.requestable=%t search.requestable=%t watchlist.requestable=%t create=%v quota_used=%d",
		detail.Request.Requestable, page.Results[0].Request.Requestable, watchlist[WatchlistKey{MediaType: MediaTypeMovie, TMDBID: tmdbID}].Requestable, err, used)
	if detail.Request.Requestable || page.Results[0].Request.Requestable ||
		watchlist[WatchlistKey{MediaType: MediaTypeMovie, TMDBID: tmdbID}].Requestable ||
		!errors.Is(err, ErrAlreadyRequested) || req != nil || used != 0 {
		t.Fatal("a completed download awaiting its scan must cover the title without consuming another quota slot")
	}
	if detail.Request.Reason != "already_requested" || detail.Request.RequestID != "" || detail.Request.Following {
		t.Fatalf("detail offered open-request actions for another account's completed request: %+v", detail.Request)
	}
	// A create that passed its service precheck earlier must still see the
	// completion when it reaches the insert transaction.
	if _, err := repo.CreateRequest(ctx, CreateRequestRecord{
		ID: "duplicate", Input: input, Requester: viewer,
	}); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("repository create after completion: err = %v, want ErrAlreadyRequested", err)
	}

	svc.presence = presentMovie(tmdbID)
	if _, err := svc.CreateRequest(ctx, viewer, input); !errors.Is(err, ErrAlreadyAvailable) {
		t.Fatalf("request after import: err = %v, want ErrAlreadyAvailable", err)
	}
	// The fulfillment pass records that the scan found the movie. A later
	// removal should allow a new request even within the cooldown.
	notifier := &fakeNotifier{}
	svc.SetFulfillmentNotifier(notifier)
	svc.notifyFulfilledPending(ctx)
	if !slices.Equal(notifier.requestIDs, []string{"original"}) {
		t.Fatalf("fulfilled requests = %v, want original", notifier.requestIDs)
	}
	svc.presence = &fakePresence{}
	detail, err = svc.GetDetail(ctx, viewer, MediaTypeMovie, tmdbID)
	if err != nil || !detail.Request.Requestable {
		t.Fatalf("detail after removal = %+v, err = %v, want requestable", detail, err)
	}
	if _, err := svc.CreateRequest(ctx, viewer, input); err != nil {
		t.Fatalf("request after removal: %v", err)
	}
	t.Log("after confirmed import and removal: detail.requestable=true create=accepted")

	// Even without a scan, the completed request stops covering the title
	// at the end of the window.
	if _, err := pool.Exec(ctx, `DELETE FROM media_requests WHERE id <> 'original'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		WITH cleared AS (
			DELETE FROM media_request_events WHERE request_id = 'original' AND event_type = 'available_in_library'
		)
		UPDATE media_requests
		SET fulfilled_notified_at = NULL, completed_at = now() - interval '24 hours' WHERE id = 'original'`); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetDetail(ctx, viewer, MediaTypeMovie, tmdbID)
	if err != nil || !detail.Request.Requestable {
		t.Fatalf("detail after expiry = %+v, err = %v, want requestable", detail, err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, userID := range []int{2, 3} {
		go func() {
			<-start
			_, err := svc.CreateRequest(ctx, testViewer(userID), input)
			results <- err
		}()
	}
	close(start)
	var accepted int
	for _, err := range []error{<-results, <-results} {
		switch {
		case err == nil:
			accepted++
		case !errors.Is(err, ErrAlreadyRequested):
			t.Fatalf("concurrent create after expiry: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent creates after expiry: accepted = %d, want 1", accepted)
	}
	t.Log("after cooldown expiry: detail.requestable=true concurrent_creates=one accepted, one already_requested")
}

func TestRetryDuringLibraryScanDatabase(t *testing.T) {
	repo, pool, svc, input := completedDownloadService(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
		VALUES ('failed-tier', 'movie', $1, $2, 'approved', 'failed', 2)
	`, input.TMDBID, input.Title); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_request_targets (request_id, quality, status)
		VALUES ('failed-tier', '1080p', 'completed'), ('failed-tier', '2160p', 'failed')
	`); err != nil {
		t.Fatal(err)
	}
	admin := testViewer(3)
	admin.IsAdmin = true
	if err := duringConcurrentCompletion(t, pool, input, func(ctx context.Context) error {
		_, err := svc.Retry(ctx, admin, "failed-tier")
		return err
	}); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("retry before scan: err = %v, want ErrAlreadyRequested", err)
	}
	failed, err := repo.GetRequest(ctx, "failed-tier")
	if err != nil || failed.Outcome != OutcomeFailed {
		t.Fatalf("request after blocked retry = %+v, err = %v, want failed", failed, err)
	}
	svc.presence = presentMovie(input.TMDBID)
	retried, err := svc.Retry(ctx, admin, "failed-tier")
	if err != nil || retried.Outcome != OutcomeActive {
		t.Fatalf("retry of failed tier with a library copy = %+v, err = %v", retried, err)
	}
}

// TMDB can replace a title's ID after its download completes and before the
// scan. The watchlist then asks under the new ID.
func TestWatchlistFormerIDDuringLibraryScanDatabase(t *testing.T) {
	repo, pool, svc, input := completedDownloadService(t)
	ctx := t.Context()
	if _, err := repo.UpdateSettings(ctx, Settings{RequestsEnabled: true, GlobalMaxRequests: 5, WatchlistRequests: true}); err != nil {
		t.Fatal(err)
	}
	viewer := testViewer(2)
	const currentID, openFormerID = 551, 549
	title := WatchlistTitle{
		MediaType: MediaTypeMovie, TMDBID: currentID, Title: input.Title,
		FormerTMDBIDs: []int{input.TMDBID, openFormerID},
	}
	wantNothingCharged := func(step string) {
		t.Helper()
		used, err := repo.CountUserRequestsSince(ctx, viewer.UserID, time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if used != 0 {
			t.Fatalf("%s: quota used = %d, want 0", step, used)
		}
	}

	states, err := svc.WatchlistRequestStates(ctx, viewer, []WatchlistTitle{title})
	if err != nil {
		t.Fatal(err)
	}
	if state := states[WatchlistKey{MediaType: MediaTypeMovie, TMDBID: currentID}]; state.Requestable || state.Reason != "already_requested" {
		t.Errorf("watchlist state before scan = %+v, want already_requested", state)
	}
	state, err := svc.RequestFromWatchlist(ctx, viewer, title)
	if err != nil || state.Requestable || state.Reason != "already_requested" || state.RequestID != "" {
		t.Errorf("watchlist add before scan = %+v, err = %v, want already_requested", state, err)
	}
	wantNothingCharged("watchlist add")
	if err := svc.RequestQueuedWatchlistTitles(ctx, viewer, []WatchlistTitle{title}); err != nil {
		t.Fatal(err)
	}
	wantNothingCharged("watchlist sync")
	if err := duringConcurrentCompletion(t, pool, input, func(ctx context.Context) error {
		_, err := svc.CreateRequest(ctx, viewer, CreateRequestInput{
			MediaType: MediaTypeMovie, TMDBID: currentID, Title: input.Title, FormerTMDBIDs: title.FormerTMDBIDs,
		})
		return err
	}); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("create during completion: err = %v, want ErrAlreadyRequested", err)
	}
	wantNothingCharged("concurrent create")

	// An open request wins over the completed one, so the add follows it.
	insertLifecycleRequest(t, repo, "open", 3, openFormerID, StatusPending)
	state, err = svc.RequestFromWatchlist(ctx, viewer, title)
	if err != nil || state.Status != StatusPending || !state.Following {
		t.Fatalf("watchlist add with an open request = %+v, err = %v, want it followed", state, err)
	}
	wantNothingCharged("follow")

	// Once the library has had the title, it can be requested again.
	if _, err := pool.Exec(ctx, `DELETE FROM media_requests WHERE id = 'open'`); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordLibraryConfirmation(ctx, "original"); err != nil {
		t.Fatal(err)
	}
	state, err = svc.RequestFromWatchlist(ctx, viewer, title)
	if err != nil || state.RequestID == "" || !state.RequestedByViewer {
		t.Fatalf("watchlist add after confirmation = %+v, err = %v, want a new request", state, err)
	}
}

// A watchlist add can still hold the title as it was before TMDB replaced its
// ID, while a later add already requested it under the new one.
func TestDelayedAddAfterIDReplacementDatabase(t *testing.T) {
	const oldID = 600
	for name, tc := range map[string]struct {
		newID int
		// waiting replaces the ID while the delayed add waits for the title
		// lock, instead of before it starts.
		waiting bool
	}{
		"replaced before the create": {newID: 601},
		// The new ID sorts first, so the locks have to be taken again.
		"replaced during the create": {newID: 599, waiting: true},
	} {
		t.Run(name, func(t *testing.T) {
			repo, pool, svc, _ := completedDownloadService(t)
			ctx := t.Context()
			if _, err := repo.UpdateSettings(ctx, Settings{RequestsEnabled: true, GlobalMaxRequests: 5, WatchlistRequests: true}); err != nil {
				t.Fatal(err)
			}
			addAlias := `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id) VALUES (1, 'movie', 'tmdb', $1::int::text)`
			if _, err := pool.Exec(ctx, addAlias, oldID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
				VALUES ('failed', 'movie', $1, 'Moved', 'approved', 'failed', 4)`, oldID); err != nil {
				t.Fatal(err)
			}
			replaceAndRequest := func(ctx context.Context, tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, addAlias, tc.newID); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
					VALUES ('winner', 'movie', $1, 'Moved', 'pending', 'active', 3)`, tc.newID)
				return err
			}

			viewer := testViewer(2)
			delayed := WatchlistTitle{MediaType: MediaTypeMovie, TMDBID: oldID, Title: "Moved"}
			var state RequestState
			add := func(ctx context.Context) (err error) {
				state, err = svc.RequestFromWatchlist(ctx, viewer, delayed)
				return err
			}
			var err error
			if tc.waiting {
				err = whileTitleLocked(t, pool, MediaTypeMovie, oldID, replaceAndRequest, add)
			} else {
				if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return replaceAndRequest(ctx, tx) }); err != nil {
					t.Fatal(err)
				}
				err = add(ctx)
			}
			if err != nil || state.Status != StatusPending || state.RequestedByViewer || !state.Following {
				t.Errorf("delayed add = %+v, err = %v, want the other request followed", state, err)
			}
			used, err := repo.CountUserRequestsSince(ctx, viewer.UserID, time.Now().Add(-time.Hour))
			if err != nil || used != 0 {
				t.Errorf("quota used = %d, err = %v, want 0", used, err)
			}

			admin := testViewer(5)
			admin.IsAdmin = true
			if _, err := svc.Retry(ctx, admin, "failed"); !errors.Is(err, ErrAlreadyRequested) {
				t.Errorf("retry under the old id: err = %v, want ErrAlreadyRequested", err)
			}
		})
	}
}

// Search and detail know only the TMDB ID they show, while creation also
// refuses a request made under another ID stored for the title. The state has
// to say what creation answers, without covering anything else.
func TestRequestStateReadsStoredAliasesDatabase(t *testing.T) {
	repo, pool, svc, input := completedDownloadService(t)
	ctx := t.Context()
	const currentID, openID, otherID = 551, 549, 777
	formerID := input.TMDBID
	insertLifecycleRequest(t, repo, "open", 3, openID, StatusPending)
	insertLifecycleRequest(t, repo, "other", 3, otherID, StatusApproved)
	// A series can have the same numbers. Its aliases say nothing about the
	// movie, so the other movie's request does not cover this one.
	if _, err := pool.Exec(ctx, `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id) VALUES
		(1, 'movie', 'tmdb', $1::int::text), (1, 'movie', 'tmdb', $2::int::text),
		(2, 'series', 'tmdb', $2::int::text), (2, 'series', 'tmdb', $3::int::text)`, formerID, currentID, otherID); err != nil {
		t.Fatal(err)
	}
	client := svc.tmdb.(*fakeTMDBClient)
	client.detail = &tmdb.MediaDetail{ID: currentID, MediaType: "movie", Title: input.Title}
	client.page = &tmdb.MediaPage{Results: []tmdb.MediaResult{
		{ID: currentID, MediaType: "movie", Title: input.Title},
		{ID: formerID, MediaType: "movie", Title: input.Title},
		{ID: otherID, MediaType: "movie", Title: "Another movie"},
	}}
	search := func(viewer Viewer) map[int]RequestState {
		t.Helper()
		page, err := svc.Search(ctx, viewer, input.Title, MediaTypeMovie, 1)
		if err != nil {
			t.Fatal(err)
		}
		states := map[int]RequestState{}
		for _, result := range page.Results {
			states[result.TMDBID] = result.Request
		}
		if len(states) != len(client.page.Results) {
			t.Fatalf("search states = %+v, want one per result under its own id", states)
		}
		return states
	}
	detail := func(viewer Viewer) RequestState {
		t.Helper()
		got, err := svc.GetDetail(ctx, viewer, MediaTypeMovie, currentID)
		if err != nil {
			t.Fatal(err)
		}
		if got.TMDBID != currentID {
			t.Fatalf("detail id = %d, want the requested %d", got.TMDBID, currentID)
		}
		return got.Request
	}

	viewer := testViewer(2)
	create := CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: currentID, Title: input.Title}
	if _, err := svc.CreateRequest(ctx, viewer, create); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("create under the current id: err = %v, want ErrAlreadyRequested", err)
	}
	blocked := RequestState{Reason: "already_requested"}
	states := search(viewer)
	if got := detail(viewer); got != blocked || states[currentID] != blocked || states[formerID] != blocked {
		t.Errorf("completed under a former id: detail = %+v, search = %+v, want already_requested", got, states)
	}
	if states[otherID].Status != StatusApproved {
		t.Errorf("other movie = %+v, want its own request", states[otherID])
	}

	// A completed request covers only the IDs the library lacks.
	svc.presence = presentMovie(formerID)
	states = search(viewer)
	if states[formerID].Reason != "already_available" || states[currentID] != blocked {
		t.Errorf("former id in the library: search = %+v, want it available and the current id requested", states)
	}
	svc.presence = &fakePresence{}

	// An open request under any of the IDs wins, and can be followed from the
	// title it is shown on.
	if _, err := pool.Exec(ctx, `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id)
		VALUES (1, 'movie', 'tmdb', $1::int::text)`, openID); err != nil {
		t.Fatal(err)
	}
	if got := detail(viewer); got.Status != StatusPending || got.Following || got.RequestID != "" {
		t.Errorf("open request of another account = %+v, want pending, not followed and without its id", got)
	}
	if got := detail(testViewer(3)); got.RequestID != "open" {
		t.Errorf("open request for its own account = %+v, want its id", got)
	}
	target := FollowTarget{MediaType: MediaTypeMovie, TMDBID: currentID}
	if state, err := svc.Follow(ctx, viewer, target); err != nil || !state.Following {
		t.Fatalf("follow under the current id = %+v, err = %v", state, err)
	}
	states = search(viewer)
	if !detail(viewer).Following || !states[currentID].Following || !states[formerID].Following {
		t.Errorf("after following: search = %+v, want both ids followed", states)
	}
	if err := svc.Unfollow(ctx, viewer, target); err != nil {
		t.Fatal(err)
	}
	if detail(viewer).Following {
		t.Error("still following after unfollowing under the current id")
	}
}

// A title's next request can be made under another of its TMDB IDs than the
// failed ones the follows wait for. The follows have to move to it all the
// same, or their profiles are not told when it is fulfilled.
func TestFollowsMoveAcrossTMDBIDsDatabase(t *testing.T) {
	const formerID, currentID, otherID = 600, 601, 700
	follower, both := testViewer(2), testViewer(4)
	link := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id)
			VALUES (1, 'movie', 'tmdb', $1::int::text), (1, 'movie', 'tmdb', $2::int::text)`, formerID, currentID); err != nil {
			t.Fatal(err)
		}
	}
	follow := func(t *testing.T, svc *Service, viewer Viewer, tmdbID int) {
		t.Helper()
		if _, err := svc.Follow(t.Context(), viewer, FollowTarget{MediaType: MediaTypeMovie, TMDBID: tmdbID}); err != nil {
			t.Fatalf("follow %d: %v", tmdbID, err)
		}
	}
	fail := func(t *testing.T, pool *pgxpool.Pool, ids ...string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `UPDATE media_requests SET outcome = 'failed' WHERE id = ANY($1)`, ids); err != nil {
			t.Fatal(err)
		}
	}
	// wantFollowers compares a request's follows, in the order they were made.
	wantFollowers := func(t *testing.T, repo *Repository, id string, viewers ...Viewer) {
		t.Helper()
		got, err := repo.ListRequestFollowers(t.Context(), Request{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		var want []Follower
		for _, v := range viewers {
			want = append(want, Follower{UserID: v.UserID, ProfileID: v.ProfileID})
		}
		if !slices.Equal(got, want) {
			t.Errorf("followers of %s = %+v, want %+v", id, got, want)
		}
	}

	t.Run("create", func(t *testing.T) {
		repo, pool, svc, _ := completedDownloadService(t)
		ctx := t.Context()
		// Before the IDs are known to be one title, each can have its own
		// request, and a profile can follow both.
		insertLifecycleRequest(t, repo, "current-failed", 5, currentID, StatusApproved)
		follow(t, svc, both, currentID)
		fail(t, pool, "current-failed")
		insertLifecycleRequest(t, repo, "former-failed", 5, formerID, StatusApproved)
		follow(t, svc, both, formerID)
		link(t, pool)
		// The request is open under the former ID and followed under the
		// current one.
		follow(t, svc, follower, currentID)
		fail(t, pool, "former-failed")
		// The series with the same number and another movie are other titles.
		insertLifecycleRequest(t, repo, "other-movie", 5, otherID, StatusApproved)
		follow(t, svc, follower, otherID)
		fail(t, pool, "other-movie")
		if _, err := pool.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
			VALUES ('same-id-series', 'series', $1, 'Series', 'approved', 'failed', 5)`, formerID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_request_follows (media_type, tmdb_id, user_id, profile_id, request_id)
			VALUES ('series', $1, $2, $3, 'same-id-series')`, formerID, follower.UserID, follower.ProfileID); err != nil {
			t.Fatal(err)
		}

		client := svc.tmdb.(*fakeTMDBClient)
		client.detail = &tmdb.MediaDetail{ID: currentID, MediaType: "movie", Title: "Moved"}
		following := func(viewer Viewer) bool {
			t.Helper()
			detail, err := svc.GetDetail(ctx, viewer, MediaTypeMovie, currentID)
			if err != nil {
				t.Fatal(err)
			}
			return detail.Request.Following
		}
		replacement, err := svc.CreateRequest(ctx, testViewer(3), CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: currentID, Title: "Moved"})
		if err != nil {
			t.Fatal(err)
		}
		if !following(follower) || !following(both) {
			t.Error("a follow did not survive the replacement under the current id")
		}
		wantFollowers(t, repo, replacement.ID, both, follower)
		wantFollowers(t, repo, "current-failed")
		wantFollowers(t, repo, "former-failed")
		wantFollowers(t, repo, "other-movie", follower)
		wantFollowers(t, repo, "same-id-series", follower)

		// The aliases go when the last watchlist drops the title. The follow
		// must still be found under its new request's ID.
		if _, err := pool.Exec(ctx, `DELETE FROM watchlist_title_aliases`); err != nil {
			t.Fatal(err)
		}
		if err := svc.Unfollow(ctx, follower, FollowTarget{MediaType: MediaTypeMovie, TMDBID: currentID}); err != nil {
			t.Fatal(err)
		}
		if following(follower) {
			t.Error("still following after unfollowing under the replacement's id")
		}

		if _, err := pool.Exec(ctx, `UPDATE media_requests SET status = 'completed', completed_at = now() WHERE id = $1`, replacement.ID); err != nil {
			t.Fatal(err)
		}
		svc.presence = presentMovie(currentID)
		notifier := &fakeNotifier{}
		svc.SetFulfillmentNotifier(notifier)
		svc.notifyFulfilledPending(ctx)
		if !slices.Equal(notifier.requestIDs, []string{replacement.ID}) ||
			!slices.Equal(notifier.followers[0], []Follower{{UserID: both.UserID, ProfileID: both.ProfileID}}) {
			t.Errorf("notified requests %v with followers %+v, want the replacement and its remaining follower once", notifier.requestIDs, notifier.followers)
		}
	})

	// The retried request can have a follow of its own from a profile that
	// also followed the other failed one.
	t.Run("retry", func(t *testing.T) {
		repo, pool, svc, _ := completedDownloadService(t)
		insertLifecycleRequest(t, repo, "former", 5, formerID, StatusApproved)
		insertLifecycleRequest(t, repo, "current", 5, currentID, StatusApproved)
		follow(t, svc, both, currentID)
		follow(t, svc, both, formerID)
		follow(t, svc, follower, currentID)
		fail(t, pool, "former", "current")
		link(t, pool)

		admin := testViewer(3)
		admin.IsAdmin = true
		if _, err := svc.Retry(t.Context(), admin, "former"); err != nil {
			t.Fatalf("retry: %v", err)
		}
		wantFollowers(t, repo, "former", both, follower)
		wantFollowers(t, repo, "current")
	})
}

// An unfollow under the ID a title had can wait behind a replacement: TMDB gave
// the title a new ID, and another account's new request moved the failed
// request's follows to it. The unfollow has to clear the moved follow, or it
// reports success and the profile is still notified.
func TestUnfollowDuringFollowTransferDatabase(t *testing.T) {
	const formerID, currentID = 600, 601
	repo, pool, svc, _ := completedDownloadService(t)
	ctx := t.Context()
	viewer := testViewer(2)
	sameAccount := Viewer{UserID: viewer.UserID, ProfileID: "profile-2"}
	sameProfileID := Viewer{UserID: 4, ProfileID: viewer.ProfileID}
	target := FollowTarget{MediaType: MediaTypeMovie, TMDBID: formerID}
	addAlias := `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id) VALUES (1, 'movie', 'tmdb', $1::int::text)`
	if _, err := pool.Exec(ctx, addAlias, formerID); err != nil {
		t.Fatal(err)
	}
	insertLifecycleRequest(t, repo, "failed", 5, formerID, StatusApproved)
	for _, v := range []Viewer{viewer, sameAccount, sameProfileID} {
		if _, err := svc.Follow(ctx, v, target); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed' WHERE id = 'failed'`); err != nil {
		t.Fatal(err)
	}

	replace := func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, addAlias, currentID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO media_requests (id, media_type, tmdb_id, title, status, outcome, requested_by_user_id)
			VALUES ('replacement', 'movie', $1, 'Moved', 'pending', 'active', 3)`, currentID); err != nil {
			return err
		}
		return adoptTitleFollows(ctx, tx, &Request{ID: "replacement", MediaType: MediaTypeMovie, TMDBID: currentID}, []int{formerID, currentID})
	}
	unfollow := func(ctx context.Context) error { return svc.Unfollow(ctx, viewer, target) }
	if err := whileTitleLocked(t, pool, MediaTypeMovie, formerID, replace, unfollow); err != nil {
		t.Fatalf("unfollow: %v", err)
	}
	followers, err := repo.ListRequestFollowers(ctx, Request{ID: "replacement"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Follower{{UserID: sameAccount.UserID, ProfileID: sameAccount.ProfileID}, {UserID: sameProfileID.UserID, ProfileID: sameProfileID.ProfileID}}
	if !slices.Equal(followers, want) {
		t.Errorf("followers after the unfollow = %+v, want %+v", followers, want)
	}
	// Nothing is left to unfollow.
	if err := unfollow(ctx); err != nil {
		t.Errorf("unfollow again: %v", err)
	}
}

// duringConcurrentCompletion runs attempt while the original request completes
// under its title lock, and returns the attempt's error once it got the lock.
func duringConcurrentCompletion(t *testing.T, pool *pgxpool.Pool, input CreateRequestInput, attempt func(context.Context) error) error {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `UPDATE media_requests SET completed_at = now() - interval '25 hours' WHERE id = 'original'`); err != nil {
		t.Fatal(err)
	}
	return whileTitleLocked(t, pool, input.MediaType, input.TMDBID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE media_requests SET completed_at = now() WHERE id = 'original'`)
		return err
	}, attempt)
}

// whileTitleLocked makes a change under a title lock, commits it once attempt
// waits for that lock, and returns the attempt's error.
func whileTitleLocked(t *testing.T, pool *pgxpool.Pool, mediaType MediaType, tmdbID int, change func(context.Context, pgx.Tx) error, attempt func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if err := titlelock.Lock(ctx, tx, string(mediaType), []int{tmdbID}); err != nil {
		t.Fatal(err)
	}
	if err := change(ctx, tx); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() { result <- attempt(ctx) }()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-result:
			t.Fatalf("attempt finished before acquiring the title lock: %v", err)
		case <-ctx.Done():
			t.Fatal("attempt did not wait for the title lock")
		case <-ticker.C:
			var waiting bool
			err := pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND $1 = ANY(pg_blocking_pids(pid))
			)`, tx.Conn().PgConn().PID()).Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				return <-result
			}
		}
	}
}

func TestLibraryConfirmationSurvivesNotificationFailureDatabase(t *testing.T) {
	_, pool, svc, input := completedDownloadService(t)
	ctx := t.Context()
	svc.presence = presentMovie(input.TMDBID)
	svc.SetFulfillmentNotifier(&fakeNotifier{err: errors.New("dispatch failed")})
	svc.notifyFulfilledPending(ctx)
	svc.notifyFulfilledPending(ctx)

	var confirmed int
	var notified bool
	err := pool.QueryRow(ctx, `
		SELECT count(e.id), r.fulfilled_notified_at IS NOT NULL
		FROM media_requests r LEFT JOIN media_request_events e ON e.request_id = r.id AND e.event_type = 'available_in_library'
		WHERE r.id = 'original' GROUP BY r.fulfilled_notified_at
	`).Scan(&confirmed, &notified)
	if err != nil || confirmed != 1 || notified {
		t.Fatalf("after two dispatch failures: confirmations = %d, notified = %t, err = %v", confirmed, notified, err)
	}
	svc.presence = &fakePresence{}
	viewer := testViewer(2)
	detail, err := svc.GetDetail(ctx, viewer, input.MediaType, input.TMDBID)
	if err != nil || !detail.Request.Requestable {
		t.Fatalf("detail after removal = %+v, err = %v, want requestable", detail, err)
	}
	if _, err := svc.CreateRequest(ctx, viewer, input); err != nil {
		t.Fatalf("request after removal and dispatch failure: %v", err)
	}
}

// The library can import a completed download under another of the title's
// TMDB IDs than the request has. That import ends the block and notifies the
// followers all the same, or every account waits out the 24 hours once the
// title is removed.
func TestLibraryImportUnderLinkedIDDatabase(t *testing.T) {
	const linkedID = 551
	// The series request is for the whole series. One for named seasons
	// completes only once the library has them under the request's own IDs.
	for _, mediaType := range []MediaType{MediaTypeMovie, MediaTypeSeries} {
		t.Run(string(mediaType), func(t *testing.T) {
			_, pool, svc, input := completedDownloadService(t)
			ctx := t.Context()
			input.MediaType = mediaType
			input.WholeSeries = mediaType == MediaTypeSeries
			if _, err := pool.Exec(ctx, `UPDATE media_requests SET media_type = $1 WHERE id = 'original'`, mediaType); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO watchlist_title_aliases (title_id, media_type, provider, provider_id)
				VALUES (1, $1, 'tmdb', $2::int::text), (1, $1, 'tmdb', $3::int::text)`, mediaType, input.TMDBID, linkedID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO media_request_follows (media_type, tmdb_id, user_id, profile_id, request_id)
				VALUES ($1, $2, 2, 'follower', 'original')`, mediaType, input.TMDBID); err != nil {
				t.Fatal(err)
			}
			svc.presence = &fakePresence{available: map[MediaType]map[int]bool{mediaType: {linkedID: true}}}
			notifier := &fakeNotifier{}
			svc.SetFulfillmentNotifier(notifier)

			// The title stays covered until a pass has seen the import.
			if _, err := svc.CreateRequest(ctx, testViewer(3), input); !errors.Is(err, ErrAlreadyRequested) {
				t.Fatalf("request between import and reconcile: err = %v, want ErrAlreadyRequested", err)
			}
			if _, err := svc.ReconcileRequests(ctx, 10); err != nil {
				t.Fatal(err)
			}
			if want := []string{fakePresenceContentID(mediaType, linkedID)}; !slices.Equal(notifier.contentIDs, want) {
				t.Errorf("notified content = %v, want %v", notifier.contentIDs, want)
			} else if !slices.Equal(notifier.followers[0], []Follower{{UserID: 2, ProfileID: "follower"}}) {
				t.Errorf("notified followers = %+v, want the one follower", notifier.followers[0])
			}

			svc.presence = &fakePresence{}
			input.TMDBID = linkedID
			if _, err := svc.CreateRequest(ctx, testViewer(3), input); err != nil {
				t.Errorf("request under the linked id after removal: %v", err)
			}
		})
	}
}

func TestReplaceFailedIsScopedToRequesterDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "mine-failed", 1, 303, StatusApproved)
	insertLifecycleRequest(t, repo, "theirs-failed", 2, 404, StatusApproved)
	// Two accounts' failed requests for one title can coexist; the active-title
	// unique index only covers active rows.
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed', tmdb_id = 303`); err != nil {
		t.Fatal(err)
	}
	insertLifecycleRequest(t, repo, "mine-other-title", 1, 505, StatusApproved)
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome = 'failed' WHERE id = 'mine-other-title'`); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.CreateRequest(ctx, CreateRequestRecord{
		ID:            "mine-again",
		Input:         CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 303, Title: "Again"},
		Status:        StatusPending,
		Outcome:       OutcomeActive,
		Requester:     Viewer{UserID: 1},
		ReplaceFailed: true,
		Quota:         &QuotaCheck{UserID: 1, WindowStart: time.Now().Add(-time.Hour), MaxRequests: 1},
	}); err != nil {
		t.Fatalf("re-request: %v", err)
	}
	if _, err := repo.GetRequest(ctx, "mine-failed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requester's failed row: err = %v, want deleted", err)
	}
	if _, err := repo.GetRequest(ctx, "theirs-failed"); err != nil {
		t.Fatalf("other account's failed row: %v, want kept", err)
	}
	if _, err := repo.GetRequest(ctx, "mine-other-title"); err != nil {
		t.Fatalf("other title's failed row: %v, want kept", err)
	}

	// Failed requests did not count against the quota of one, and the
	// re-request now fills it.
	if _, err := repo.CreateRequest(ctx, CreateRequestRecord{
		ID:        "over-quota",
		Input:     CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 606, Title: "Over quota"},
		Status:    StatusPending,
		Outcome:   OutcomeActive,
		Requester: Viewer{UserID: 1},
		Quota:     &QuotaCheck{UserID: 1, WindowStart: time.Now().Add(-time.Hour), MaxRequests: 1},
	}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("request over the quota: err = %v, want ErrQuotaExceeded", err)
	}
}

func TestApproveTwiceSubmitsOnce(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive}
	svc, router := newRoutedService(store)
	admin := Viewer{UserID: 1, IsAdmin: true}

	if _, err := svc.Approve(context.Background(), admin, "r1"); err != nil {
		t.Fatalf("first approve: %v", err)
	}
	if _, err := svc.Approve(context.Background(), admin, "r1"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second approve: err = %v, want ErrInvalidState", err)
	}
	if router.fulfillCalls != 1 {
		t.Fatalf("fulfill calls = %d, want 1", router.fulfillCalls)
	}
}

func TestApproveKeepsApprovalWhenSubmissionFails(t *testing.T) {
	store := newFakeStore()
	store.integrations = []Integration{routerInst("router-1")}
	store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusPending, Outcome: OutcomeActive}
	router := &fakeRouterProvider{fulfillErr: ErrIntegrationUnreachable}
	svc := newTestService(store)
	svc.SetRouterProvider(router)

	req, err := svc.Approve(context.Background(), Viewer{UserID: 1, IsAdmin: true}, "r1")
	if err != nil {
		t.Fatalf("Approve returned error: %v", err)
	}
	if req.Status != StatusApproved || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want approved/active", req.Status, req.Outcome)
	}
	if req.LastError == "" || req.NextSubmitAt == nil {
		t.Fatalf("request = %+v, want the failure recorded and a retry scheduled", req)
	}

	// A reconcile pass during the backoff does not call the router again.
	if _, err := svc.submitApprovedRequest(context.Background(), *req, Viewer{}, nil); err != nil {
		t.Fatalf("resubmit during backoff: %v", err)
	}
	if router.fulfillCalls != 1 {
		t.Fatalf("fulfill calls = %d, want 1 (backoff not elapsed)", router.fulfillCalls)
	}
}

// lapsingRouter succeeds, but while the call is in flight its claim lapses and
// meanwhile changes the request as another actor would.
type lapsingRouter struct {
	*fakeRouterProvider
	store     *fakeStore
	meanwhile func(req *Request)
}

func (r lapsingRouter) Fulfill(ctx context.Context, installationID int, capabilityID string, req Request, qualities []Quality, conns []ResolvedRouterConnection) ([]RouterTarget, string, error) {
	r.store.mu.Lock()
	r.meanwhile(r.store.requests[req.ID])
	r.store.mu.Unlock()
	return r.fakeRouterProvider.Fulfill(ctx, installationID, capabilityID, req, qualities, conns)
}

func TestSubmitSuccessWithExpiredLeaseIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meanwhile func(req *Request)
		want      func(req *Request) bool
	}{
		{
			name: "withdrawn",
			meanwhile: func(req *Request) {
				req.SubmitLeaseUntil = nil
				req.Outcome = OutcomeCancelled
			},
			want: func(req *Request) bool { return req.Outcome == OutcomeCancelled },
		},
		{
			name: "claimed again",
			meanwhile: func(req *Request) {
				newer := time.Now().Add(time.Hour)
				req.SubmitLeaseUntil = &newer
			},
			want: func(req *Request) bool {
				return req.Status == StatusApproved && req.Outcome == OutcomeActive && req.SubmitLeaseUntil != nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.integrations = []Integration{routerInst("router-1")}
			store.requests["r1"] = &Request{ID: "r1", MediaType: MediaTypeMovie, TMDBID: 550, Status: StatusApproved, Outcome: OutcomeActive}
			svc := newTestService(store)
			svc.SetRouterProvider(lapsingRouter{&fakeRouterProvider{}, store, tc.meanwhile})

			req, err := svc.submitApprovedRequest(context.Background(), *store.requests["r1"], Viewer{}, nil)
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if !tc.want(req) {
				t.Fatalf("request = %+v, want the state the other actor left", req)
			}
			if targets := store.targets["r1"]; len(targets) != 0 {
				t.Fatalf("targets = %+v, want none recorded by the stale attempt", targets)
			}
		})
	}
}

// DeleteTarget and RecomputeStatus write only while the caller's claim holds
// the request, as RecordSubmission does (#4184).
func TestClaimedTargetWritesNeedTheClaimDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "r1", 1, 101, StatusApproved)
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets (request_id, quality, status, last_error)
		VALUES ('r1', '1080p', 'completed', ''), ('r1', '2160p', 'failed', 'radarr 4k unreachable')`); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := repo.ClaimSubmission(ctx, "r1", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	lease, stale := *claimed.SubmitLeaseUntil, claimed.SubmitLeaseUntil.Add(-time.Second)
	targets, err := repo.ListTargets(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	var failedID int64
	for _, target := range targets {
		if target.Status == StatusFailed {
			failedID = target.ID
		}
	}

	if err := repo.DeleteTarget(ctx, "r1", failedID, stale); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("delete with a stale lease: err = %v, want ErrInvalidState", err)
	}
	if _, err := repo.RecomputeStatus(ctx, "r1", stale, Viewer{}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("recompute with a stale lease: err = %v, want ErrInvalidState", err)
	}
	if got, err := repo.ListTargets(ctx, "r1"); err != nil || len(got) != 2 {
		t.Fatalf("after stale writes: targets = %+v err = %v, want both kept", got, err)
	}
	if got, err := repo.GetRequest(ctx, "r1"); err != nil || got.Status != StatusApproved {
		t.Fatalf("after stale writes: request = %+v err = %v, want approved", got, err)
	}

	if err := repo.DeleteTarget(ctx, "r1", failedID, lease); err != nil {
		t.Fatalf("delete with the lease: %v", err)
	}
	if err := repo.DeleteTarget(ctx, "r1", failedID, lease); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete again: err = %v, want ErrNotFound", err)
	}
	req, err := repo.RecomputeStatus(ctx, "r1", lease, Viewer{})
	if err != nil {
		t.Fatalf("recompute with the lease: %v", err)
	}
	if req.Status != StatusCompleted || req.Outcome != OutcomeActive {
		t.Fatalf("request = %s/%s, want completed/active", req.Status, req.Outcome)
	}
}
