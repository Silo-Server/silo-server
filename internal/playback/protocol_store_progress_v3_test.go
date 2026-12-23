package playback

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func progressTestAttempt(sessionID string) AttemptRecordV3 {
	return AttemptRecordV3{PlaybackAttemptID: uuid.NewString(), SessionID: sessionID, UserID: 1, ProfileID: "p", RequestDigest: "d", ExpiresAt: time.Now().Add(time.Hour)}
}

func TestMemoryPlanStoreStopOnce(t *testing.T) {
	store := NewMemoryPlanStoreV3()
	ctx := t.Context()
	sessionID := uuid.NewString()
	if err := store.SaveAttempt(ctx, progressTestAttempt(sessionID)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProgress(ctx, sessionID, ProgressSampleV3{Sequence: 2, Position: 20}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.StopAttempt(ctx, sessionID, "nope", nil, StopMetadata{}); !errors.Is(err, ErrInvalidStopIDV3) {
		t.Fatalf("invalid id: %v", err)
	}
	stopID := uuid.NewString()
	final := ProgressSampleV3{Sequence: 3, Position: 30}
	receipt, first, err := store.StopAttempt(ctx, sessionID, stopID, &final, StopMetadata{})
	if err != nil || !first || receipt.StopID != stopID || *receipt.Accepted != final {
		t.Fatalf("first: %+v %v %v", receipt, first, err)
	}
	receipt.HistoryID = "h1"
	if err := store.RecordStopReceipt(ctx, sessionID, receipt); err != nil {
		t.Fatal(err)
	}
	replay, first, err := store.StopAttempt(ctx, sessionID, uuid.NewString(), &ProgressSampleV3{Sequence: 9}, StopMetadata{})
	if err != nil || first || replay != receipt {
		t.Fatalf("replay: %+v %v %v", replay, first, err)
	}
	if _, err := store.ApplyProgress(ctx, sessionID, ProgressSampleV3{Sequence: 10}); !errors.Is(err, ErrAttemptStoppedV3) {
		t.Fatalf("after stop: %v", err)
	}
	if err := store.RecordStopReceipt(ctx, sessionID, StopReceiptV3{StopID: uuid.NewString()}); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("foreign receipt: %v", err)
	}
	// An older final sample does not move a stop backward.
	other := uuid.NewString()
	if err := store.SaveAttempt(ctx, progressTestAttempt(other)); err != nil {
		t.Fatal(err)
	}
	last := ProgressSampleV3{Sequence: 7, Position: 70}
	if _, err := store.ApplyProgress(ctx, other, last); err != nil {
		t.Fatal(err)
	}
	if r, first, err := store.StopAttempt(ctx, other, uuid.NewString(), &ProgressSampleV3{Sequence: 6}, StopMetadata{}); err != nil || !first || *r.Accepted != last {
		t.Fatalf("older final: %+v %v %v", r, first, err)
	}
}
