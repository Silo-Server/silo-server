package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// attemptStore answers every read with one result, standing in for the shared
// store, whose database clock decides what counts as expired.
type attemptStore struct {
	rec *playback.AttemptRecordV3
	err error
}

func (s attemptStore) GetAttemptByPlaybackAttemptID(context.Context, string) (*playback.AttemptRecordV3, error) {
	return s.rec, s.err
}

// TestAttemptBindingLeavesExpiryToTheStore: the binding checks ownership, the
// file and the sample, and leaves expiry to the store. A node's clock can run
// ahead of the database's, so an attempt the store returns is live even when
// its expiry is already past by this node's clock, and one the store does not
// find is refused.
func TestAttemptBindingLeavesExpiryToTheStore(t *testing.T) {
	const file, profile = 7, "p1"
	live := &playback.AttemptRecordV3{
		UserID: 1, ProfileID: profile, EffectiveMediaFileID: file,
		LastSample: &playback.ProgressSampleV3{},
		// The node's clock reads this as an hour ago.
		ExpiresAt: time.Now().Add(-time.Hour),
	}
	for _, tc := range []struct {
		name    string
		store   attemptStore
		refused bool
	}{
		{"an attempt the store reads as live", attemptStore{rec: live}, false},
		{"an attempt the store does not find", attemptStore{err: playback.ErrSessionNotFound}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &WatchCompanionHandler{Attempts: tc.store}
			err := h.bindAttempt(t.Context(), ItemViewer{ProfileID: profile, UserID: 1},
				WatchRecapRequest{FileID: file, Kind: companion.KindPreviously, AttemptID: "attempt"})
			var apiErr *APIError
			switch {
			case tc.refused && (!errors.As(err, &apiErr) || apiErr.Field != "playback_attempt_id"):
				t.Fatalf("bindAttempt = %v, want the playback_attempt_id validation failure", err)
			case !tc.refused && err != nil:
				t.Fatalf("bindAttempt = %v, want the attempt accepted", err)
			}
		})
	}
}
