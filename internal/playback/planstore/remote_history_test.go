package planstore

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestRemoteHistoryOwnershipDB(t *testing.T) {
	ctx, pool, plans, first := newLifecycleAttemptDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	record, err := plans.GetAttempt(ctx, first)
	must(err)
	user, profile := record.UserID, record.ProfileID
	_, err = pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", user, profile)
	must(err)
	sync := func(outputs []remotehistory.Output, starts ...remotehistory.Start) {
		t.Helper()
		must(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return remotehistory.Sync(ctx, tx, user, profile, outputs, starts) }))
	}
	role := func(session string) remotehistory.Policy {
		t.Helper()
		p, err := NewPostgres(pool).RemoteHistory(ctx, user, profile, session)
		must(err)
		return p
	}
	reserve := func(src string, outputs []remotehistory.Output) string {
		t.Helper()
		session, id := uuid.NewString(), uuid.NewString()
		sync(outputs, remotehistory.Start{SourceSessionID: src, AttemptID: id})
		must(plans.SaveAttempt(ctx, playback.AttemptRecordV3{PlaybackAttemptID: id, SessionID: session, UserID: user, ProfileID: profile, RequestedMediaFileID: record.RequestedMediaFileID, EffectiveMediaFileID: record.EffectiveMediaFileID, CurrentPlanID: "playing", ExpiresAt: time.Now().Add(time.Hour)}))
		if role(session).Writer {
			t.Fatal("target can write before confirmation")
		}
		return session
	}
	lead := remotehistory.Output{SessionID: first, Writer: true}
	second := reserve(first, []remotehistory.Output{lead})
	follower := remotehistory.Output{SessionID: second}
	sync([]remotehistory.Output{lead, follower})
	if owner := role(first); !owner.Writer || !owner.Checkpoint || owner.ViewingID != first || role(second).Writer {
		t.Fatalf("unexpected group ownership %+v", owner)
	}
	stale, err := plans.ApplyProgress(ctx, second, playback.ProgressSampleV3{Sequence: 1, Position: 5})
	must(err)
	// A live follower missed its roster lease. Its next report is solo,
	// even though it shares the viewing with the original writer.
	sync([]remotehistory.Output{lead})
	if role(first).Checkpoint {
		t.Error("missing follower prevented the final history entry")
	}
	follower.Writer = true
	sync([]remotehistory.Output{follower, lead})
	if !role(first).Writer || role(second).Writer {
		t.Fatal("rejoining follower displaced the active writer or created two writers")
	}
	sync([]remotehistory.Output{follower})
	if role(first).Writer || !role(second).Writer || role(second).Accepts(stale.AcceptedAt) {
		t.Error("leader change did not fence old samples")
	}
	// Either player may be the only one that returns from a partition.
	sync([]remotehistory.Output{lead})
	if !role(first).Writer || role(second).Writer {
		t.Error("returning leader was permanently retired")
	}
	sync([]remotehistory.Output{follower})
	follower.Yielding = true
	sync([]remotehistory.Output{follower})
	if !role(second).Checkpoint {
		t.Error("yield would end the viewing")
	}
	third := reserve(second, nil)
	// The start command timed out before a playing target reported its session.
	sync(nil)
	sync([]remotehistory.Output{{SessionID: third, Writer: true}})
	final := role(third)
	if final.ViewingID != first || !final.Writer || final.Checkpoint || role(second).Writer {
		t.Fatalf("transfer split the viewing %+v", final)
	}
	// A stale heartbeat on another replica must not reattach a retired writer.
	sync([]remotehistory.Output{lead, {SessionID: third, Writer: true}})
	if role(first).Writer {
		t.Fatal("retired writer revived")
	}

	// A new leader elected while the group is stopping cannot write over
	// the original leader's stop.
	last := remotehistory.Output{SessionID: third, Writer: true}
	fourth := reserve(third, []remotehistory.Output{last})
	follow := remotehistory.Output{SessionID: fourth}
	sync([]remotehistory.Output{last, follow})
	last.Finishing = true
	sync([]remotehistory.Output{last, follow})
	if role(third).Checkpoint {
		t.Fatal("stop all left the viewing open")
	}
	_, _, err = plans.StopAttempt(ctx, third, uuid.NewString(), nil)
	must(err)
	follow.Finishing, follow.Writer = true, true
	sync([]remotehistory.Output{follow})
	if role(fourth).Writer {
		t.Fatal("a follower became a second writer while stopping all")
	}
}

func TestRemoteCheckpointUsesWinningStopDB(t *testing.T) {
	ctx, pool, plans, session := newLifecycleAttemptDB(t)
	attempt, err := plans.GetAttempt(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	store, err := pgstore.NewPostgresProvider(pool).ForUser(ctx, attempt.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: attempt.ProfileID, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", attempt.UserID, attempt.ProfileID); err != nil {
		t.Fatal(err)
	}
	sync := func(outputs ...remotehistory.Output) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return remotehistory.Sync(ctx, tx, attempt.UserID, attempt.ProfileID, outputs, nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	sync(remotehistory.Output{SessionID: session, Writer: true, Yielding: true})
	stopID := uuid.NewString()
	receipt, _, err := plans.StopAttempt(ctx, session, stopID, &playback.ProgressSampleV3{Sequence: 1, Position: 600})
	if err != nil {
		t.Fatal(err)
	}
	// Another replica acknowledged the yield while the finalizer was delayed.
	sync()
	owner, err := plans.RemoteHistory(ctx, attempt.UserID, attempt.ProfileID, session)
	if err != nil || owner.Accepts(receipt.AcceptedSampleAt) ||
		!owner.AcceptsStop(receipt.AcceptedSampleAt, stopID) ||
		owner.AcceptsStop(receipt.AcceptedSampleAt, uuid.NewString()) {
		t.Fatalf("yielded source must retain only the winning checkpoint: %+v, %v", owner, err)
	}
	write := func(id string, want bool) {
		t.Helper()
		sample := userstore.PlaybackSample{SessionID: session, Sequence: 1, AcceptedAt: receipt.AcceptedSampleAt, StopID: id}
		wrote, _, err := userstore.WritePlaybackProgress(ctx, store, sample, attempt.ProfileID, "movie", 600, 3600, userstore.ProgressThresholds{}, userstore.VersionHints{})
		if err != nil || wrote != want {
			t.Fatalf("checkpoint wrote=%t err=%v want=%t", wrote, err, want)
		}
	}
	write("", false)
	write(uuid.NewString(), false)
	write(stopID, true)
	if err := store.SetProgress(ctx, attempt.ProfileID, "movie", 420, 3600, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	write(stopID, false)
}
