package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestReplacementCapacityRollbackDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, _, _, must := transferFixture(t)
	owner := playback.NewSessionManager(2, 1)
	peer := playback.NewSessionManager(2, 1)
	New(pool, owner)
	New(pool, peer)
	source, err := owner.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false)
	must(err)
	startEncoder := func() (*playback.Session, error) {
		return peer.StartSessionWithFilesContext(ctx, user, "other", file, file, playback.PlayTranscode, false)
	}

	// The replan owns an encoder slot until preparation fails, even if the
	// viewer disconnects before the handler's deferred rollback.
	request, cancel := context.WithCancel(ctx)
	must(owner.CheckReplacementAllowed(request, source.ID, playback.PlayTranscode, false))
	cancel()
	// A stream update that never consumed the pending route cannot release it.
	update, err := owner.ApplyReplacement(source.ID, playback.SessionReplacement{
		EffectiveMediaFileID: file,
		StreamState:          playback.SessionStreamState{PlayMethod: playback.PlayDirect},
	})
	must(err)
	must(owner.RollbackReplacement(source.ID, update))
	if _, err := startEncoder(); !errors.Is(err, playback.ErrTooManyTranscodes) {
		t.Fatalf("pending replacement did not reserve the encoder: %v", err)
	}
	owner.CancelReplacementReservation(source.ID)
	other, err := startEncoder()
	if err != nil {
		t.Fatalf("failed preparation left the encoder reserved on another replica: %v", err)
	}
	if _, err := peer.StartSessionWithFilesContext(ctx, user, "other", file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("rollback lost the original stream slot: %v", err)
	}
	must(peer.StopSession(other.ID))

	// A failed durable commit cancels the transport first, then restores
	// the local plan. Neither replica should retain a provisional encoder.
	replacement := playback.SessionReplacement{
		EffectiveMediaFileID: file,
		StreamState:          playback.SessionStreamState{PlayMethod: playback.PlayTranscode, TranscodeRouteSet: true},
	}
	must(owner.CheckReplacementAllowed(ctx, source.ID, playback.PlayTranscode, false))
	rollback, err := owner.ApplyReplacement(source.ID, replacement)
	must(err)
	owner.CancelReplacementReservation(source.ID)
	must(owner.RollbackReplacement(source.ID, rollback))
	local, err := owner.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayTranscode, false)
	must(err)
	must(owner.StopSession(local.ID))
	other, err = startEncoder()
	must(err)
	must(peer.StopSession(other.ID))

	// A newer replica won the same session. Cleanup on the old replica
	// must leave the winner's transcode claim intact.
	must(owner.CheckReplacementAllowed(ctx, source.ID, playback.PlayTranscode, false))
	winner := playback.NewSessionManager(2, 1)
	New(pool, winner)
	winner.RegisterReconstructed(&playback.Session{ID: source.ID, UserID: user, ProfileID: source.ProfileID, MediaFileID: file, PlayMethod: playback.PlayDirect})
	must(winner.CheckReplacementAllowed(ctx, source.ID, playback.PlayTranscode, false))
	_, err = winner.ApplyReplacement(source.ID, replacement)
	must(err)
	winner.CancelReplacementReservation(source.ID)
	owner.CancelReplacementReservation(source.ID)
	if _, err := startEncoder(); !errors.Is(err, playback.ErrTooManyTranscodes) {
		t.Fatalf("old cancellation released the committed encoder: %v", err)
	}
}
