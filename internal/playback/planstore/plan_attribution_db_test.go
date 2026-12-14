package planstore

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// seedAttemptFile opens the test database and adds the user and the media file
// an attempt needs, with cleanup. It skips the test when no database is set.
func seedAttemptFile(t *testing.T) (pool *pgxpool.Pool, userID, fileID int) {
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

	unique := "plan-attribution-" + uuid.NewString()
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, unique).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, unique).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folderID, "/fixtures/"+unique+".mkv").Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	return pool, userID, fileID
}

// An attempt records which transport each of its plans was served on: the
// start writes the first entry, a completed replan appends through its
// compare-and-set statement, and a plan summary's read returns the reported
// plan's distinct entries, trusted. A writer that predates the column moves
// current_replan_request_id and leaves the column alone, which makes every later
// read untrusted.
func TestAttemptPlanAttributionHistoryDB(t *testing.T) {
	ctx := t.Context()
	pool, userID, fileID := seedAttemptFile(t)
	store := NewPostgres(pool)

	p1Direct7 := playback.PlanAttributionEntryV3{PlanID: "plan-1", MediaTransport: playback.MediaTransportDirectV3, PathGeneration: 7}
	p1Regular := playback.PlanAttributionEntryV3{PlanID: "plan-1", MediaTransport: playback.MediaTransportRegularV3}
	p2Regular := playback.PlanAttributionEntryV3{PlanID: "plan-2", MediaTransport: playback.MediaTransportRegularV3}

	session, attempt := uuid.NewString(), uuid.NewString()
	plan := playback.PlanV3{ProtocolVersion: 3, PlanID: "plan-1", SessionID: session, Delivery: playback.DeliveryOriginalHTTPV3}
	record := playback.AttemptRecordV3{
		PlaybackAttemptID: attempt, SessionID: session, UserID: userID, ProfileID: "profile-1",
		RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, CurrentPlanID: "plan-1", CurrentPlan: plan,
		NormalizedRequest: playback.StartRequestV3{ProtocolVersion: 3, FileID: fileID, PlaybackAttemptID: attempt},
		RequestDigest:     "digest",
		ExpiresAt:         time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond),
		StartResponse:     playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, SessionID: session, PlaybackPlan: &plan},
		PlanAttribution:   playback.StartPlanAttribution(&p1Direct7),
	}
	if err := store.SaveAttempt(ctx, record); err != nil {
		t.Fatal(err)
	}

	// requireReads checks the stored value and the plan read of both keys.
	requireReads := func(step string, wantStored *playback.PlanAttributionV3, planID string, wantEntries []playback.PlanAttributionEntryV3, wantTrusted bool) {
		t.Helper()
		got, err := store.GetAttempt(ctx, session)
		if err != nil || !reflect.DeepEqual(got.PlanAttribution, wantStored) {
			t.Fatalf("%s: stored attribution %+v, %v; want %+v", step, got.PlanAttribution, err, wantStored)
		}
		bySession, err := store.GetAttemptPlanIdentity(ctx, session, planID)
		if err != nil {
			t.Fatalf("%s: GetAttemptPlanIdentity: %v", step, err)
		}
		byAttempt, err := store.GetAttemptPlanIdentityByPlaybackAttemptID(ctx, attempt, planID)
		if err != nil {
			t.Fatalf("%s: GetAttemptPlanIdentityByPlaybackAttemptID: %v", step, err)
		}
		for name, identity := range map[string]*playback.AttemptPlanIdentityV3{"by session": bySession, "by attempt": byAttempt} {
			if !reflect.DeepEqual(identity.Entries, wantEntries) || identity.Trusted != wantTrusted {
				t.Fatalf("%s: plan %s read %s as entries %+v trusted %v; want entries %+v trusted %v", step, planID, name, identity.Entries, identity.Trusted, wantEntries, wantTrusted)
			}
			if identity.PlaybackAttemptID != attempt || identity.SessionID != session || identity.UserID != userID || identity.ProfileID != "profile-1" {
				t.Fatalf("%s: identity read %s = %+v; want the attempt's own", step, name, identity.AttemptIdentityV3)
			}
		}
	}
	requireReads("after the start", playback.StartPlanAttribution(&p1Direct7), "plan-1", []playback.PlanAttributionEntryV3{p1Direct7}, true)

	replan := func(base, id, planID string, entry *playback.PlanAttributionEntryV3) {
		t.Helper()
		lease, err := store.BeginReplan(ctx, session, id, "digest-"+id, base, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("BeginReplan %s: %v", id, err)
		}
		next := record
		next.CurrentPlanID, next.CurrentReplanRequestID = planID, id
		next.CurrentPlan.PlanID = planID
		next.PlanAttribution = playback.ReplanPlanAttribution(id, entry)
		response, _ := json.Marshal(playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3})
		if err := store.CompleteReplan(ctx, session, id, lease.LeaseToken, base, response, next); err != nil {
			t.Fatalf("CompleteReplan %s: %v", id, err)
		}
	}
	replan("", "replan-1", "plan-2", &p2Regular)
	afterFirst := &playback.PlanAttributionV3{Rev: "replan-1", Plans: []playback.PlanAttributionEntryV3{p1Direct7, p2Regular}}
	requireReads("after a replan to plan-2", afterFirst, "plan-1", []playback.PlanAttributionEntryV3{p1Direct7}, true)
	requireReads("after a replan to plan-2", afterFirst, "plan-2", []playback.PlanAttributionEntryV3{p2Regular}, true)
	requireReads("after a replan to plan-2", afterFirst, "plan-3", nil, true)

	// The same plan served again on another transport is a second entry.
	replan("replan-1", "replan-2", "plan-1", &p1Regular)
	afterSecond := &playback.PlanAttributionV3{Rev: "replan-2", Plans: []playback.PlanAttributionEntryV3{p1Direct7, p2Regular, p1Regular}}
	requireReads("after plan-1 on another transport", afterSecond, "plan-1", []playback.PlanAttributionEntryV3{p1Direct7, p1Regular}, true)

	// A writer that predates the column commits a replan with a plain UPDATE of
	// current_replan_request_id and leaves plan_attribution alone.
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET current_replan_request_id = 'replan-older-writer' WHERE session_id = $1::uuid`, session); err != nil {
		t.Fatal(err)
	}
	requireReads("after an older writer's replan", afterSecond, "plan-1", nil, false)
	requireReads("after an older writer's replan", afterSecond, "plan-2", nil, false)
}

// A plan_id can be adopted again after a replan replaced it, and a plan
// summary names only the plan_id. The plan read keeps the first replacement
// as the plan's supersession bound even while it is current again, so an
// earlier adoption's late summary is never read as still playing.
func TestAttemptPlanIdentitySupersededAcrossReadoptionDB(t *testing.T) {
	ctx := t.Context()
	pool, userID, fileID := seedAttemptFile(t)
	store := NewPostgres(pool)

	session, attempt := uuid.NewString(), uuid.NewString()
	plan := playback.PlanV3{ProtocolVersion: 3, PlanID: "plan-a", SessionID: session, Delivery: playback.DeliveryOriginalHTTPV3}
	entry := func(planID string) *playback.PlanAttributionEntryV3 {
		return &playback.PlanAttributionEntryV3{PlanID: planID, MediaTransport: playback.MediaTransportRegularV3}
	}
	record := playback.AttemptRecordV3{
		PlaybackAttemptID: attempt, SessionID: session, UserID: userID, ProfileID: "profile-1",
		RequestedMediaFileID: fileID, EffectiveMediaFileID: fileID, CurrentPlanID: "plan-a", CurrentPlan: plan,
		NormalizedRequest: playback.StartRequestV3{ProtocolVersion: 3, FileID: fileID, PlaybackAttemptID: attempt},
		RequestDigest:     "digest",
		ExpiresAt:         time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond),
		StartResponse:     playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, SessionID: session, PlaybackPlan: &plan},
		PlanAttribution:   playback.StartPlanAttribution(entry("plan-a")),
	}
	if err := store.SaveAttempt(ctx, record); err != nil {
		t.Fatal(err)
	}
	replan := func(base, id, planID string) {
		t.Helper()
		lease, err := store.BeginReplan(ctx, session, id, "digest-"+id, base, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatalf("BeginReplan %s: %v", id, err)
		}
		next := record
		next.CurrentPlanID, next.CurrentReplanRequestID = planID, id
		next.CurrentPlan.PlanID = planID
		next.PlanAttribution = playback.ReplanPlanAttribution(id, entry(planID))
		replanned := next.CurrentPlan
		response, _ := json.Marshal(playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, SessionID: session, PlaybackPlan: &replanned})
		if err := store.CompleteReplan(ctx, session, id, lease.LeaseToken, base, response, next); err != nil {
			t.Fatalf("CompleteReplan %s: %v", id, err)
		}
	}
	replan("", "replan-to-b", "plan-b")
	replan("replan-to-b", "replan-back-to-a", "plan-a")

	var firstReplacement time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM playback_v3_replans WHERE session_id = $1::uuid AND replan_request_id = 'replan-to-b'`, session).Scan(&firstReplacement); err != nil {
		t.Fatal(err)
	}
	identity, err := store.GetAttemptPlanIdentity(ctx, session, "plan-a")
	if err != nil {
		t.Fatal(err)
	}
	if identity.CurrentPlanID != "plan-a" || identity.SupersededAt == nil || !identity.SupersededAt.Equal(firstReplacement) {
		t.Fatalf("plan-a read while current again: current %q superseded %v; want plan-a superseded at %v", identity.CurrentPlanID, identity.SupersededAt, firstReplacement)
	}
}
