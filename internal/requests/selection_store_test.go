package requests

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/jackc/pgx/v5/pgconn"
)

func newSelectionRecord(id, version string, user, tmdbID int, seasons ...int) CreateRequestRecord {
	in := CreateRequestRecord{
		ID:        id,
		Requester: Viewer{UserID: user, ProfileID: "profile"},
		Input:     CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: tmdbID, Title: "Title"},
	}
	if len(seasons) > 0 {
		in.Input.MediaType, in.Input.Seasons = MediaTypeSeries, seasons
	}
	if version != "" {
		in.RequesterChoices.Intent = &VersionIntent{Selection: version}
	}
	return in
}

func TestIndependentSelectionsDatabase(t *testing.T) {
	// Use the migrated table. A LIKE clone omits the compatibility trigger
	// and would not catch it blocking a new writer's second selection.
	pool, prefix, first, second, _ := newRequestRowsDB(t)
	repo := NewRepository(pool, nil)
	title := 1100000000 + first
	ctx := t.Context()
	results := make(chan error, 2)
	for _, in := range []CreateRequestRecord{
		newSelectionRecord(prefix+"original", legacyStandardSlot, first, title),
		newSelectionRecord(prefix+"extra", versionUHD, second, title),
	} {
		go func() {
			_, err := repo.CreateRequest(ctx, in)
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent disjoint requests: %v", err)
		}
	}
	for _, version := range []string{"", legacyStandardSlot, versionUHD, versionBoth} {
		if _, err := repo.CreateRequest(ctx, newSelectionRecord(prefix+"duplicate", version, first, title)); !errors.Is(err, ErrAlreadyRequested) {
			t.Fatalf("overlapping %q: %v", version, err)
		}
	}
	for _, id := range []int{first, second} {
		if count, err := repo.CountUserRequestsSince(ctx, id, time.Time{}); err != nil || count != 1 {
			t.Fatalf("user %d quota = %d, %v", id, count, err)
		}
	}
	active, err := repo.ListActiveSelections(ctx, MediaTypeMovie, []int{title})
	if err != nil || len(active[title]) != 2 {
		t.Fatalf("active selections: %v %v", active, err)
	}
}

// An older binary knows only the title-wide unique index. Exercise its SQL
// against the migrated table with the actual compatibility trigger installed.
func TestLegacySelectionWritersDatabase(t *testing.T) {
	_, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	for _, op := range []string{"insert", "retry", "optional"} {
		t.Run(op, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			prefix := fmt.Sprintf("legacy-m8-%d", time.Now().UnixNano())
			var owner int
			if err := tx.QueryRow(ctx, `INSERT INTO public.users (username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			id := 1000000000 + owner
			insert := `INSERT INTO public.media_requests (id,media_type,tmdb_id,title,status,outcome,requested_by_user_id,requested_by_profile_id,requester_choices)
				VALUES ($1,'movie',$2,'Title','pending',$3,$4,'profile',$5)`
			if _, err := tx.Exec(ctx, insert, prefix, id, "active", owner, `{"intent":{"selection":"standard"}}`); err != nil {
				t.Fatal(err)
			}
			if op == "optional" {
				if _, err := tx.Exec(ctx, `UPDATE public.media_requests SET status='completed' WHERE id=$1`, prefix); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, `INSERT INTO public.media_request_targets(request_id,quality,status,job,operation_key,dispatch)
					VALUES ($1,'2160p','queued','{"optional":true}',$1,'accepted')`, prefix); err != nil {
					t.Fatal(err)
				}
			}
			if op == "retry" {
				if _, err := tx.Exec(ctx, insert, prefix+"failed", id, "failed", owner, `{"intent":{"selection":"both"}}`); err != nil {
					t.Fatal(err)
				}
				_, err = tx.Exec(ctx, `UPDATE public.media_requests SET outcome='active' WHERE id=$1`, prefix+"failed")
			} else {
				_, err = tx.Exec(ctx, insert, prefix+"new", id, "active", owner, `{}`)
			}
			var pg *pgconn.PgError
			if !errors.As(err, &pg) || pg.Code != "23505" {
				t.Fatalf("unfenced %s: %v", op, err)
			}
		})
	}
}

func TestSelectionFollowersDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	follower := Viewer{UserID: 2, ProfileID: "other"}
	for _, version := range []string{legacyStandardSlot, versionUHD} {
		if _, err := repo.CreateRequest(ctx, newSelectionRecord(version, version, 1, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.FollowTitle(ctx, FollowTarget{MediaType: MediaTypeMovie, TMDBID: 100}, follower); !errors.Is(err, ErrInvalidState) {
		t.Errorf("ambiguous title follow: %v", err)
	}
	for _, id := range []string{legacyStandardSlot, versionUHD} {
		if err := repo.FollowSelection(ctx, id, follower); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.UnfollowTitle(ctx, FollowTarget{MediaType: MediaTypeMovie, TMDBID: 100}, follower); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("ambiguous unfollow: %v", err)
	}
	if err := repo.UnfollowSelection(ctx, versionUHD, follower); err != nil {
		t.Fatal(err)
	}
	if follows, err := repo.FollowedRequests(ctx, []string{legacyStandardSlot, versionUHD}, follower); err != nil || len(follows) != 1 || !follows[legacyStandardSlot] {
		t.Fatalf("wrong follow: %v %v", follows, err)
	}
	other := Viewer{UserID: 2, ProfileID: "another"}
	if err := repo.FollowSelection(ctx, versionUHD, other); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_requests SET outcome='failed'"); err != nil {
		t.Fatal(err)
	}
	in := newSelectionRecord("new", legacyStandardSlot, 1, 100)
	in.ReplaceFailed = true
	if _, err := repo.CreateRequest(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetRequest(ctx, versionUHD); err != nil {
		t.Errorf("lost failed sibling: %v", err)
	}
	for id, v := range map[string]Viewer{"new": follower, versionUHD: other} {
		recipients, err := repo.ListRequestFollowers(ctx, Request{ID: id})
		if err != nil || len(recipients) != 1 || recipients[0].ProfileID != v.ProfileID {
			t.Fatalf("wrong recipients of %s: %v %v", id, recipients, err)
		}
	}

	// A follower of an automatically planned Standard order did not ask
	// for the optional 4K copy. The Standard replacement owns the follow.
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("auto", "", 1, 101)); err != nil {
		t.Fatal(err)
	}
	if err := repo.FollowSelection(ctx, "auto", follower); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET outcome='failed' WHERE id='auto';
        INSERT INTO media_request_targets(request_id,quality,status,job,operation_key,dispatch)
        VALUES ('auto','1080p','failed','{}','primary','rejected'),
               ('auto','2160p','failed','{"optional":true}','extra','rejected')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("standard-replacement", legacyStandardSlot, 1, 101)); err != nil {
		t.Fatal(err)
	}
	followed, err := repo.FollowedRequests(ctx, []string{"auto", "standard-replacement"}, follower)
	if err != nil || !followed["standard-replacement"] || followed["auto"] {
		t.Fatalf("automatic follow not adopted: %v %v", followed, err)
	}

	t.Run("season card after replacement", testSeasonCardAfterReplacement)
}

func testSeasonCardAfterReplacement(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	follower := Viewer{UserID: 2, ProfileID: "other"}
	if _, err := pool.Exec(ctx, `CREATE TABLE media_items (LIKE public.media_items INCLUDING ALL);
		INSERT INTO media_items (content_id, type, title, tmdb_id) VALUES ('series', 'series', 'Harbor', '102')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("season-one", "", 1, 102, 1)); err != nil {
		t.Fatal(err)
	}
	active, err := repo.ListActiveSelections(ctx, MediaTypeSeries, []int{102})
	if err != nil || len(active[102]) != 1 || len(active[102][0].Seasons) != 1 {
		t.Fatalf("season 1 offer: %v %v", active, err)
	}
	first := active[102][0]
	card := FollowTarget{MediaType: MediaTypeSeries, TMDBID: 102, CatalogSeriesID: "series", Season: first.Seasons[0]}
	if _, err := repo.SetOutcome(ctx, first.ID, guardWithdrawable, OutcomeCancelled, Viewer{}, ""); err != nil {
		t.Fatal(err)
	}
	replacement, err := repo.CreateRequest(ctx, newSelectionRecord("season-two", "", 1, 102, 2))
	if err != nil {
		t.Fatal(err)
	}
	checkFollowers := func(id string, want int) {
		t.Helper()
		if got, err := repo.ListRequestFollowers(ctx, Request{ID: id}); err != nil || len(got) != want {
			t.Fatalf("followers of %s: %v %v, want %d", id, got, err, want)
		}
	}
	// The production follow pins the request ID before writing. Even when
	// that ID names the replacement, the old card must not follow season 2.
	card.requestID = replacement.ID
	if err := repo.UnfollowTitle(ctx, card, follower); err != nil {
		t.Fatalf("no existing follow: %v", err)
	}
	if err := repo.FollowTitle(ctx, card, follower); !errors.Is(err, ErrInvalidState) {
		t.Errorf("stale follow: %v", err)
	}
	checkFollowers(replacement.ID, 0)
	current := card
	current.Season = 2
	if err := repo.FollowTitle(ctx, current, follower); err != nil {
		t.Fatal(err)
	}
	if err := repo.UnfollowTitle(ctx, card, follower); !errors.Is(err, ErrInvalidState) {
		t.Errorf("stale unfollow: %v", err)
	}
	checkFollowers(replacement.ID, 1)
	if err := repo.UnfollowTitle(ctx, current, follower); err != nil {
		t.Fatal(err)
	}
	checkFollowers(replacement.ID, 0)
	if _, err := repo.SetOutcome(ctx, replacement.ID, guardWithdrawable, OutcomeCancelled, Viewer{}, ""); err != nil {
		t.Fatal(err)
	}
	whole := newSelectionRecord("whole", "", 1, 102)
	whole.Input.MediaType = MediaTypeSeries
	if _, err := repo.CreateRequest(ctx, whole); err != nil {
		t.Fatal(err)
	}
	card.requestID = whole.ID
	if err := repo.FollowTitle(ctx, card, follower); err != nil {
		t.Fatalf("whole-series follow: %v", err)
	}
	checkFollowers(whole.ID, 1)
	if err := repo.UnfollowTitle(ctx, card, follower); err != nil {
		t.Fatalf("whole-series unfollow: %v", err)
	}
	checkFollowers(whole.ID, 0)
}

func TestRetrySelectionDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	first := newSelectionRecord("original", legacyStandardSlot, 1, 55, 1, 3)
	if _, err := repo.CreateRequest(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_requests SET outcome='failed' WHERE id='original'"); err != nil {
		t.Fatal(err)
	}
	// A separate season can still proceed. Adding a companion for season 3
	// races a retry of the original request and must have only one winner.
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("separate", legacyStandardSlot, 1, 55, 2)); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	go func() { _, err := repo.ReopenFailed(ctx, "original", Viewer{UserID: 1}); results <- err }()
	go func() {
		in := newSelectionRecord("companion", versionUHD, 2, 55, 3)
		in.RequesterChoices.Intent.Includes = []string{legacyStandardSlot}
		_, err := repo.CreateRequest(ctx, in)
		results <- err
	}()
	var winners int
	for range 2 {
		if err := <-results; err == nil {
			winners++
		} else if !errors.Is(err, ErrAlreadyRequested) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent winners: %d", winners)
	}
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("overlap", versionBoth, 3, 55, 3, 4)); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("season overlap: %v", err)
	}
}

func TestSelectionReservationsDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	in := newSelectionRecord("primary", "", 1, 77)
	in.RequesterChoices.AutomaticVersion = legacyStandardSlot
	req, err := repo.CreateRequest(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	req, err = repo.SavePending(ctx, *req, StatusApproved, Viewer{UserID: 1}, RequesterChoices{}, false)
	if err != nil || req.RequesterChoices.AutomaticVersion != legacyStandardSlot {
		t.Fatalf("automatic reservation: %+v %v", req, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_requests SET status='completed' WHERE id='primary'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_request_targets(request_id,quality,status,job,operation_key,dispatch)
		VALUES ('primary','1080p','completed','{}','hd','verified'),
		       ('primary','2160p','queued','{"optional":true}','extra','accepted')`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("repeat-uhd", versionUHD, 2, 77)); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("duplicated optional order: %v", err)
	}
	if _, err := repo.CreateRequest(ctx, newSelectionRecord("replacement", legacyStandardSlot, 2, 77)); err != nil {
		t.Fatalf("optional order blocked missing standard: %v", err)
	}

	t.Run("provider results", testProviderReservations)
	t.Run("optional order after approval", testOptionalReservation)
}

func languageSelection(id, lang string, user, title int, seasons ...int) CreateRequestRecord {
	r := resultRequirement{PluginID: "example.desk", CapabilityID: "languages", ResultID: lang, Label: "Audio " + lang,
		Attributes: &v1.FulfillmentAttributes{Height: 1080, AudioLanguage: lang}}
	ref := resultRef(Integration{PluginID: r.PluginID, CapabilityID: r.CapabilityID}, lang)
	record := newSelectionRecord(id, ref, user, title, seasons...)
	record.RequesterChoices.Intent.ResultLabel = r.Label
	record.RequesterChoices.Intent.ResultRefs = []string{ref}
	record.RequesterChoices.RequiredResults = []resultRequirement{r}
	return record
}

func languageOrder(t *testing.T, reqID, key string, result resultRequirement, optional bool) Target {
	t.Helper()
	job, err := json.Marshal(plannedJob{PluginID: result.PluginID, Capability: result.CapabilityID, Optional: optional,
		Job: &v1.FulfillmentJob{Key: key, ResultId: result.ResultID, Attributes: result.Attributes}})
	if err != nil {
		t.Fatal(err)
	}
	return Target{RequestID: reqID, Quality: Quality1080p, Status: StatusQueued, Dispatch: dispatchPrepared, OperationKey: key, Job: job}
}

func testProviderReservations(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	first := languageSelection("primary", "ja", 1, 125, 1, 2)
	original, err := repo.CreateRequest(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	follower := Viewer{UserID: 3, ProfileID: "follower"}
	if err := repo.FollowSelection(ctx, original.ID, follower); err != nil {
		t.Fatal(err)
	}
	dub := languageSelection("dub", "fr", 2, 125, 2)
	if _, err := repo.CreateRequest(ctx, dub); err != nil {
		t.Errorf("distinct languages at the same height conflicted: %v", err)
	}
	alias := languageSelection("alias", "ja", 2, 125, 2, 3)
	if _, err := repo.CreateRequest(ctx, alias); !errors.Is(err, ErrAlreadyRequested) {
		t.Errorf("duplicate result on overlapping seasons: %v", err)
	}
	alias.Input.Seasons = []int{3}
	if _, err := repo.CreateRequest(ctx, alias); err != nil {
		t.Fatalf("different season: %v", err)
	}
	changed := first.RequesterChoices
	changed.RequiredResults = dub.RequesterChoices.RequiredResults
	if _, err := repo.SavePending(ctx, *original, StatusApproved, Viewer{IsAdmin: true}, changed, false); !errors.Is(err, ErrInvalidState) {
		t.Errorf("approval changed a selected result: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE media_requests SET outcome='failed' WHERE id='primary'"); err != nil {
		t.Fatal(err)
	}
	other := languageSelection("other", "de", 2, 125, 1, 2)
	if _, err := repo.CreateRequest(ctx, other); err != nil {
		t.Fatalf("new language: %v", err)
	}
	if _, err := repo.ReopenFailed(ctx, original.ID, Viewer{IsAdmin: true}); err != nil {
		t.Fatalf("retry beside a different language: %v", err)
	}
	got, err := repo.FollowedRequests(ctx, []string{original.ID, other.ID}, follower)
	if err != nil || !got[original.ID] || got[other.ID] {
		t.Fatalf("follows changed language: %v, %v", got, err)
	}
}

func testOptionalReservation(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	first := languageSelection("automatic", "ja", 1, 126)
	first.RequesterChoices.Intent = nil
	first.Status = StatusApproved
	if _, err := repo.CreateRequest(ctx, first); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := repo.ClaimSubmission(ctx, first.ID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %t, %v", ok, err)
	}
	dub := languageSelection("dub", "fr", 2, 126)
	if _, err := repo.CreateRequest(ctx, dub); err != nil {
		t.Fatal(err)
	}
	jobs := []Target{
		languageOrder(t, first.ID, "required", first.RequesterChoices.RequiredResults[0], false),
		languageOrder(t, first.ID, "optional", dub.RequesterChoices.RequiredResults[0], true),
	}
	if _, err := repo.RecordSubmission(ctx, first.ID, claimLease(*claimed), jobs, Viewer{}); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ListTargets(ctx, first.ID)
	if err != nil || len(rows) != 1 || rows[0].OperationKey != "required" {
		t.Fatalf("duplicated an independently requested optional job: %d, %v", len(rows), err)
	}
}

func TestConcurrentSelectionQuotaDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	results := make(chan error, 2)
	for _, version := range []string{legacyStandardSlot, versionUHD} {
		go func() {
			in := newSelectionRecord(version, version, 1, 160)
			in.Quota = &QuotaCheck{UserID: 1, WindowStart: time.Now().Add(-time.Hour), MaxRequests: 1}
			_, err := repo.CreateRequest(ctx, in)
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, ErrQuotaExceeded) {
		t.Fatalf("expected one admission and one quota denial: %v %v", a, b)
	}
}
