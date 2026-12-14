package planstore

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// An old first-frame notification must not activate a canceled session, and
// two replicas may announce only one start for the scheduled selection.
func TestWatchPartyPreparationDB(t *testing.T) {
	pool, user, file := seedAttemptFile(t)
	ctx := t.Context()
	store := NewPostgres(pool)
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
		won, err := store.ActivateWatchPartyPreparation(ctx, room, record.SessionID, 8)
		if err != nil || won != want {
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
	if err := store.SaveAttempt(ctx, duplicate); err != nil {
		t.Fatal(err)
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
		receipt, first, err := store.StopAttempt(ctx, id, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 20})
		if err != nil || receipt.Unplayed != unplayed || first == unplayed || (receipt.Accepted == nil) != unplayed {
			t.Fatalf("stop = %+v, first=%v err=%v", receipt, first, err)
		}
	}
}
