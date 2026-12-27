package playback

import (
	"context"
	"errors"
	"testing"
)

// The account's limits are known even when the other nodes' use is not.
func TestReconstructionKeepsLocalLimitsWithoutSharedCapacity(t *testing.T) {
	manager := NewSessionManager(1, 1)
	manager.SetSharedAdmission(func(context.Context, Session, SessionLimits, bool) (SharedClaim, error) {
		return SharedClaim{}, errors.New("database is down")
	}, func(context.Context, *Session) { t.Error("released a slot another server holds") })
	rebuild := func(id string) error {
		transcodes := &TranscodeManager{Sessions: manager}
		_, err := transcodes.registerReconstructedSession(t.Context(), &Session{ID: id, UserID: 1, PlayMethod: PlayDirect})
		return err
	}
	if err := rebuild("first"); err != nil {
		t.Fatalf("playback did not survive a restart: %v", err)
	}
	if err := rebuild("second"); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("rebuilt past the account limit: %v", err)
	}
	if err := manager.StopSession("first"); err != nil {
		t.Fatal(err)
	}
}
