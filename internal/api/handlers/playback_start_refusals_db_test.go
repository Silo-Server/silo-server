package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

// refusalRow is a stored refusal as the Problems view will read it.
type refusalRow struct {
	Reason, MediaItemID, ClientName, ClientBuild, DevicePlatform, DeviceModel string
	MediaFileID                                                               int
}

// refusalStart is a start of a real file on a Postgres plan store that the
// routing policy refuses: a device enrolled direct_only has no legal route
// when every egress is pinned to proxies.
type refusalStart struct {
	pool    *pgxpool.Pool
	handler *PlaybackHandler
	request playback.StartRequestV3
	caller  PlaybackCaller
	user    int
	file    int
}

func newRefusalStart(t *testing.T, wrap func(playback.PlanStoreV3) playback.PlanStoreV3) *refusalStart {
	t.Helper()
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user, folder, file int
	name := "start-refusal-" + uuid.NewString()
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type, name) VALUES ('movies', $1) RETURNING id`, name).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The account cascades attempts and refusals; the folder cascades the file.
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user)
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	if err := pool.QueryRow(ctx, `INSERT INTO media_files(media_folder_id, file_path) VALUES ($1, $2) RETURNING id`, folder, "/fixtures/"+name+".mp4").Scan(&file); err != nil {
		t.Fatal(err)
	}

	source := v3HandlerFixtureFile(t)
	source.ID = file
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3}}
	handler := NewPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: map[int]*models.MediaFile{file: source}})
	handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{source.ContentID: {source}}}
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.InstallationID = serviceInstallation
	handler.JWTSecret = "start-refusal-secret"
	handler.DirectState = state
	handler.NodePlanner = &directPlannerV3{state: state, proxies: directProxiesV3(1)}
	handler.PlanStoreV3 = planstore.NewPostgres(pool)
	if wrap != nil {
		handler.PlanStoreV3 = wrap(handler.PlanStoreV3)
	}
	proxyOnlyRoutingV3(handler)

	request := v3HandlerStartRequest()
	request.FileID = file
	request.PlaybackAttemptID = "attempt-" + uuid.NewString()
	request.MediaTransport = playback.MediaTransportRegularV3
	request.Capabilities.VideoDecode[0].MaxBitrateKbps = 100_000
	request.ClientPlaybackContext.Device.Model = "Pixel Test"
	return &refusalStart{
		pool: pool, handler: handler, request: request, user: user, file: file,
		caller: PlaybackCaller{
			UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv-1",
			ClientName: "Silo Android", ClientVersion: "1.3.0", ClientBuild: "31", DeclaredDevice: DeviceMetadata{DeviceID: "device-1", DevicePlatform: "android"},
		},
	}
}

func (f *refusalStart) ctx() context.Context {
	ctx := apimw.SetClaims(context.Background(), &auth.Claims{UserID: f.user, Role: "user", TokenType: auth.TokenTypeAccess})
	return apimw.SetProfileID(ctx, "profile-1")
}

func (f *refusalStart) start(t *testing.T) playback.DecisionResponseV3 {
	t.Helper()
	response, err := f.handler.StartPlaybackV2(f.ctx(), f.caller, f.request)
	if err != nil || response.Terminal == nil {
		t.Fatalf("start: err=%v terminal=%+v; want a terminal refusal", err, response.Terminal)
	}
	return response
}

func (f *refusalStart) rows(t *testing.T) []refusalRow {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `
		SELECT reason, media_item_id, COALESCE(client_name, '-'), COALESCE(client_build, '-'), COALESCE(device_platform, '-'), COALESCE(device_model, '-'), media_file_id
		FROM playback_start_refusals WHERE user_id = $1 ORDER BY id`, f.user)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []refusalRow
	for rows.Next() {
		var r refusalRow
		if err := rows.Scan(&r.Reason, &r.MediaItemID, &r.ClientName, &r.ClientBuild, &r.DevicePlatform, &r.DeviceModel, &r.MediaFileID); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *refusalStart) expectRows(t *testing.T, want ...refusalRow) {
	t.Helper()
	got := f.rows(t)
	if len(got) != len(want) {
		t.Fatalf("refusal rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("refusal row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// failingRefusalStore is a plan store whose refusal insert fails.
type failingRefusalStore struct{ playback.PlanStoreV3 }

func (failingRefusalStore) RecordStartRefusal(context.Context, playback.StartRefusalV3) error {
	return errors.New("insert failed")
}

// TestStartRefusalRowsDB pins which refused starts leave a row: a start the
// server refuses after saving the attempt leaves one, with the client, device
// and reason the Problems view groups by; a replay and a 503 leave none; and a
// failed insert counts the loss without changing the answer.
func TestStartRefusalRowsDB(t *testing.T) {
	t.Run("a_refused_start_stores_one_row_and_its_replay_none", testRefusedStartStoresOneRow)
	t.Run("a_failure_after_the_attempt_was_saved_stores_the_transports_reason", testPostSaveFailureStoresItsReason)
	t.Run("a_dependency_outage_stores_no_row", testDependencyOutageStoresNoRow)
	t.Run("a_failed_insert_counts_and_keeps_the_answer", testFailedInsertCountsAndKeepsTheAnswer)
}

func testRefusedStartStoresOneRow(t *testing.T) {
	f := newRefusalStart(t, nil)

	response := f.start(t)

	want := refusalRow{
		Reason: response.Terminal.Reason, MediaItemID: "movie-1", ClientName: "Silo Android", ClientBuild: "31",
		DevicePlatform: "android", DeviceModel: "Pixel Test", MediaFileID: f.file,
	}
	if want.Reason != "routing_policy_unsatisfied" {
		t.Fatalf("fixture: terminal reason %q, want routing_policy_unsatisfied", want.Reason)
	}
	f.expectRows(t, want)

	replayed := f.start(t)
	if replayed.Terminal.Reason != want.Reason {
		t.Fatalf("replayed terminal %q, want %q", replayed.Terminal.Reason, want.Reason)
	}
	f.expectRows(t, want)
}

func testPostSaveFailureStoresItsReason(t *testing.T) {
	f := newRefusalStart(t, nil)
	session := uuid.NewString()
	digests := playbackStartRequestDigestsV3{current: "digest"}
	if err := f.handler.PlanStoreV3.SaveAttempt(t.Context(), playback.AttemptRecordV3{
		PlaybackAttemptID: f.request.PlaybackAttemptID, SessionID: session, UserID: f.user, ProfileID: "profile-1",
		RequestedMediaFileID: f.file, EffectiveMediaFileID: f.file, NormalizedRequest: f.request, RequestDigest: digests.current,
		ExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond),
	}); err != nil {
		t.Fatal(err)
	}
	subject := startRefusalSubjectV3{client: playback.ClientInfo{Name: "Silo Android", Build: "31", DevicePlatform: "android"}, mediaItemID: "movie-1"}

	_, err := f.handler.refuseStartV3(f.ctx(), f.user, "profile-1", f.request, digests, f.file, f.file, subject,
		&transportErrorV3{reason: "internal_error", message: "Failed to commit the live playback session.", attemptPersisted: true})
	if err != nil {
		t.Fatalf("refuse start: %v", err)
	}

	f.expectRows(t, refusalRow{
		Reason: "internal_error", MediaItemID: "movie-1", ClientName: "Silo Android", ClientBuild: "31",
		DevicePlatform: "android", DeviceModel: "Pixel Test", MediaFileID: f.file,
	})
}

func testDependencyOutageStoresNoRow(t *testing.T) {
	f := newRefusalStart(t, nil)

	_, err := f.handler.refuseStartV3(f.ctx(), f.user, "profile-1", f.request, playbackStartRequestDigestsV3{current: "digest"}, f.file, f.file,
		startRefusalSubjectV3{}, &transportErrorV3{reason: "internal_error", message: "store down", attemptPersisted: true, dependencyUnavailable: true})

	if err == nil {
		t.Fatal("refuse start returned no error, want the 503's dependency error")
	}
	f.expectRows(t)
}

func testFailedInsertCountsAndKeepsTheAnswer(t *testing.T) {
	f := newRefusalStart(t, func(store playback.PlanStoreV3) playback.PlanStoreV3 { return failingRefusalStore{store} })
	before := evidenceLostCount(t, playback.EvidenceLostRefusalWriteFailed)

	response := f.start(t)

	if response.Terminal.Reason != "routing_policy_unsatisfied" {
		t.Fatalf("terminal %q, want the refusal the client would have seen anyway", response.Terminal.Reason)
	}
	if got := evidenceLostCount(t, playback.EvidenceLostRefusalWriteFailed) - before; got != 1 {
		t.Fatalf("refusal_write_failed rose by %v, want 1", got)
	}
}
