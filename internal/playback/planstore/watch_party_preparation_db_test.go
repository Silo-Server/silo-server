package planstore

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// An old first-frame notification must not activate a canceled session, and
// two replicas may announce only one start for the scheduled selection.
func TestWatchPartyPreparationDB(t *testing.T) {
	pool, user, file := seedAttemptFile(t)
	ctx := t.Context()
	store := NewPostgres(pool)
	t.Run("bounded changes", func(t *testing.T) {
		testPartyChangeBatches(t, pool)
	})
	t.Run("viewer still loading", func(t *testing.T) {
		testPartyExpiry(t, pool, user, file)
	})
	room := uuid.NewString()
	record := playback.AttemptRecordV3{
		PlaybackAttemptID: uuid.NewString(), SessionID: uuid.NewString(), UserID: user, ProfileID: "watcher", CurrentPlanID: "base",
		RequestedMediaFileID: file, EffectiveMediaFileID: file, ExpiresAt: time.Now().Add(time.Hour), PartyPreparationRevision: 8,
		NormalizedRequest: playback.StartRequestV3{WatchPartyPreparation: &playback.WatchPartyPreparationV3{RoomID: room, TransitionID: "next"}},
	}
	if err := store.SaveAttempt(ctx, record); err != nil {
		t.Fatal(err)
	}
	read, err := store.GetAttempt(ctx, record.SessionID)
	if err != nil || read.PartyPreparationRevision != 8 || read.NormalizedRequest.WatchPartyPreparation.TransitionID != "next" {
		t.Fatalf("preparation not persisted: %v", err)
	}
	receipt, err := store.ApplyProgress(ctx, record.SessionID, playback.ProgressSampleV3{Sequence: 1, Position: 10})
	if err != nil || receipt.Accepted != nil || receipt.Outcome != playback.ProgressStaleSampleV3 {
		t.Fatalf("progress before first frame: %+v %v", receipt, err)
	}
	duplicate := record
	duplicate.PlaybackAttemptID, duplicate.SessionID = uuid.NewString(), uuid.NewString()
	if err := store.SaveAttempt(ctx, duplicate); !errors.Is(err, playback.ErrPartyPreparationExists) {
		t.Fatalf("duplicate preparation: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_together_rooms(id,code,join_token,host_user_id,host_profile_id,phase,playback_state,selection_revision,selected_file_id,anchor_updated_at,runtime)
 VALUES ($1,$1,$1,$2,'watcher','playing','playing',8,$3, NOW()+INTERVAL '1 minute',
 jsonb_build_object('members',jsonb_build_object('m-1',jsonb_build_object('session_id',$4::text,'connected',true))))`, room, user, file, record.SessionID); err != nil {
		t.Fatal(err)
	}
	activate := func(want bool) {
		t.Helper()
		var submitted bool
		won, err := store.ActivateWatchPartyPreparation(ctx, room, record.SessionID, 8, func(pgx.Tx) error {
			submitted = true
			return nil
		})
		if err != nil || won != want || submitted != want {
			t.Fatalf("activation = %v, %v; want %v", won, err, want)
		}
	}
	activate(false)
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET anchor_updated_at=NOW() WHERE id=$1`, room); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET selection_revision=9 WHERE id=$1`, room); err != nil {
		t.Fatal(err)
	}
	activate(false)
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET selection_revision=8 WHERE id=$1`, room); err != nil {
		t.Fatal(err)
	}
	activate(true)
	activate(false)
	testReplacementAfterActivation(t, pool, store, room, record, duplicate)
}

func testReplacementAfterActivation(t *testing.T, pool *pgxpool.Pool, store *Postgres, room string, record, duplicate playback.AttemptRecordV3) {
	t.Helper()
	ctx := t.Context()
	if err := store.SaveAttempt(ctx, duplicate); err != nil {
		t.Fatal(err)
	}
	// An expired stream from this member must not reserve the unique room
	// slot until the general cleanup job runs.
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET expires_at=NOW() WHERE session_id=$1`, duplicate.SessionID); err != nil {
		t.Fatal(err)
	}
	duplicate.PlaybackAttemptID, duplicate.SessionID = uuid.NewString(), uuid.NewString()
	if err := store.SaveAttempt(ctx, duplicate); err != nil {
		t.Fatalf("replace expired preparation: %v", err)
	}
	stopped, err := store.CancelWatchPartyPreparations(ctx, room, "next", time.Time{})
	if err != nil || len(stopped) != 1 || stopped[0] != duplicate.SessionID {
		t.Fatalf("cancel = %v %v", stopped, err)
	}
	changes, err := store.PartyPreparationChanges(ctx, []string{record.SessionID, duplicate.SessionID})
	if err != nil || len(changes) != 2 {
		t.Fatalf("cross node reconciliation: %v %v", changes, err)
	}
	for _, change := range changes {
		if change.Stopped != (change.SessionID == duplicate.SessionID) {
			t.Fatalf("reconciliation state: %+v", change)
		}
	}
	for id, unplayed := range map[string]bool{record.SessionID: false, duplicate.SessionID: true} {
		receipt, first, err := store.StopAttempt(ctx, id, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 20}, playback.StopMetadata{})
		if err != nil || receipt.Unplayed != unplayed || first == unplayed || (receipt.Accepted == nil) != unplayed {
			t.Fatalf("stop = %+v, first=%v err=%v", receipt, first, err)
		}
	}
}

// Missing IDs report stopped once each even when the sweep spans batches.
func testPartyChangeBatches(t *testing.T, pool *pgxpool.Pool) {
	ids := make([]string, 1025)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	request := slices.Concat(ids, []string{ids[0], ids[len(ids)-1]})
	start := pool.Stat().AcquireCount()
	changes, err := NewPostgres(pool).PartyPreparationChanges(t.Context(), request)
	queries := pool.Stat().AcquireCount() - start
	if err != nil || len(changes) != len(ids) || queries < 2 || queries > 10 {
		t.Fatalf("got %d changes in %d queries, want %d unique results in bounded batches: %v", len(changes), queries, len(ids), err)
	}
}

func testPartyExpiry(t *testing.T, pool *pgxpool.Pool, user, file int) {
	ctx := t.Context()
	store := NewPostgres(pool)
	room, id := uuid.NewString(), uuid.NewString()
	record := playback.AttemptRecordV3{
		PlaybackAttemptID: uuid.NewString(), SessionID: id, UserID: user, ProfileID: "viewer", CurrentPlanID: "base",
		RequestedMediaFileID: file, EffectiveMediaFileID: file, ExpiresAt: time.Now().Add(time.Hour), PartyPreparationRevision: 8,
		NormalizedRequest: playback.StartRequestV3{WatchPartyPreparation: &playback.WatchPartyPreparationV3{RoomID: room, TransitionID: "next"}},
	}
	if err := store.SaveAttempt(ctx, record); err != nil {
		t.Fatal(err)
	}
	// A historical cutoff isolates this sweep from other live test attempts.
	cutoff := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET created_at=$2 WHERE session_id=$1`, id, cutoff.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_together_rooms(id,code,join_token,host_user_id,host_profile_id,phase,playback_state,selection_revision,selected_file_id,anchor_updated_at,runtime)
 VALUES ($1,$1,$1,$2,'viewer','playing','playing',8,$3, NOW()-INTERVAL '1 minute',
 jsonb_build_object('released_transition','next','members',jsonb_build_object($2::int::text || ':viewer',
 jsonb_build_object('user_id',$2::int,'profile_id','viewer','session_id',$4::text,'connected',true,'lease_until',NOW()+INTERVAL '30 seconds'))))`, room, user, file, id); err != nil {
		t.Fatal(err)
	}
	sweep := func(wantStop bool) {
		t.Helper()
		stopped, err := store.CancelWatchPartyPreparations(ctx, "", "", cutoff)
		if err != nil || slices.Contains(stopped, id) != wantStop {
			t.Fatalf("sweep returned %v, %v, want stopped=%v", stopped, err, wantStop)
		}
	}
	sweep(false)
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET runtime=jsonb_set(runtime, ARRAY['members',$2::int::text||':viewer','session_id'],'""') WHERE id=$1`, room, user); err != nil {
		t.Fatal(err)
	}
	sweep(false)
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET runtime=jsonb_set(runtime, ARRAY['members',$2::int::text||':viewer','lease_until'],to_jsonb(NOW()-INTERVAL '1 minute')) WHERE id=$1`, room, user); err != nil {
		t.Fatal(err)
	}
	sweep(true)
}
