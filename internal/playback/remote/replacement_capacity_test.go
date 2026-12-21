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
	// A recovering replica still sees the last committed direct recipe.
	// Its admission must leave both the encoder and its undo token intact.
	recovered := playback.NewSessionManager(2, 1)
	New(pool, recovered)
	_, err = recovered.RegisterReconstructedWithLimits(ctx, &playback.Session{
		ID: source.ID, UserID: user, ProfileID: source.ProfileID, MediaFileID: file, PlayMethod: playback.PlayDirect,
	})
	must(err)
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
	must(recovered.StopSession(source.ID))
	if _, err := startEncoder(); !errors.Is(err, playback.ErrTooManyTranscodes) {
		t.Fatalf("dropping the recovered copy lost the pending encoder: %v", err)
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

	// A failed runtime rebuild must release only the provisional encoder
	// it added to the existing direct slot.
	rebuilt, err := recovered.RegisterReconstructedWithLimits(ctx, &playback.Session{
		ID: source.ID, UserID: user, ProfileID: source.ProfileID, MediaFileID: file, PlayMethod: playback.PlayTranscode,
	})
	must(err)
	if !recovered.RollbackReconstructedToneMap(rebuilt) {
		t.Fatal("failed reconstruction did not roll back")
	}
	other, err = startEncoder()
	if err != nil {
		t.Fatalf("failed reconstruction left its encoder reserved: %v", err)
	}
	if _, err := peer.StartSessionWithFilesContext(ctx, user, "other", file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("reconstruction rollback lost the original stream slot: %v", err)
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

func TestStoppedDuringSharedAdmissionDB(t *testing.T) {
	for _, winner := range []bool{false, true} {
		t.Run(map[bool]string{false: "stopped", true: "newer admission"}[winner], func(t *testing.T) {
			ctx := t.Context()
			pool, user, file, _, _, must := transferFixture(t)
			owner, peer := playback.NewSessionManager(1, 1), playback.NewSessionManager(1, 1)
			api := New(pool, owner)
			New(pool, peer)
			owner.SetSharedAdmission(func(ctx context.Context, s playback.Session, limits playback.SessionLimits, reconstruct bool) (playback.SharedClaim, error) {
				// Stop while the shared admission is waiting for the account lock.
				must(owner.StopSession(s.ID))
				claim, err := api.admit(ctx, s, limits, reconstruct)
				must(err)
				if winner {
					// Another replica replans between our insert and local cleanup.
					next := playback.NewSessionManager(1, 1)
					New(pool, next)
					next.RegisterReconstructed(&s)
					must(next.CheckReplacementAllowed(ctx, s.ID, playback.PlayTranscode, false))
				}
				return claim, nil
			}, api.release)
			if _, err := owner.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrSessionNotFound) {
				t.Errorf("returned a stopped session: %v", err)
			}
			_, err := peer.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false)
			if winner && !errors.Is(err, playback.ErrTooManyStreams) {
				t.Fatalf("cleanup lost the newer reservation: %v", err)
			}
			if !winner && err != nil {
				t.Fatalf("stopped session retained capacity: %v", err)
			}
		})
	}
}
