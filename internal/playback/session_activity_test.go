package playback

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCompatExpiryRechecksLocalActivityAfterSharedRead(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
	session.IsJellyfinCompat = true
	old := time.Now().Add(-time.Hour)
	session.LastActivityAt = old
	manager.SetCompatActivityReader(func(context.Context, []Session) (map[string]time.Time, error) {
		// This call proves the shared reader runs outside the manager lock.
		if err := manager.UpdateProgress(session.ID, 42, true); err != nil {
			t.Fatal(err)
		}
		return map[string]time.Time{session.ID: old}, nil
	})
	manager.SetCompatExpiryClaimer(func(context.Context, []SessionExpiryCandidate) (map[string]bool, error) {
		t.Fatal("claimed newly active session")
		return nil, nil
	})
	if expired := manager.CleanInactive(time.Minute, time.Minute); len(expired) != 0 {
		t.Fatal("expired concurrent local activity")
	}
	got, err := manager.GetSession(session.ID)
	if err != nil || got.Position != 42 || !got.IsPaused || !got.LastActivityAt.After(old) {
		t.Fatalf("session=%+v err=%v", got, err)
	}
}

func TestDurableCompatRetainsStreamAdmissionUntilExpiry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		compat, shared bool
		wantBlocked    bool
	}{
		{"durable compatibility", true, true, true},
		{"native session", false, true, false},
		{"local compatibility", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewSessionManager(1, 0)
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
			session.IsJellyfinCompat = tc.compat
			session.LastActivityAt = time.Now().Add(-time.Hour)
			session.PlanCommittedAt = session.LastActivityAt
			if tc.shared {
				manager.SetCompatExpiryClaimer(func(context.Context, []SessionExpiryCandidate) (map[string]bool, error) {
					return map[string]bool{session.ID: true}, nil
				})
			}
			_, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
			if tc.wantBlocked {
				if !errors.Is(err, ErrTooManyStreams) {
					t.Fatalf("start=%v", err)
				}
				if _, err := manager.RegisterReconstructedWithLimits(t.Context(), &Session{ID: "reconstructed", UserID: 1, ProfileID: "profile", PlayMethod: PlayDirect}); !errors.Is(err, ErrTooManyStreams) {
					t.Fatalf("reconstruct=%v", err)
				}
				if expired := manager.CleanInactive(time.Minute, time.Minute); len(expired) != 1 {
					t.Fatalf("expired=%d", len(expired))
				}
				if _, err := manager.StartSession(1, "profile", 2, PlayDirect, false); err != nil {
					t.Fatalf("slot not released after durable expiry: %v", err)
				}
			} else if err != nil {
				t.Fatalf("legacy/native admission changed: %v", err)
			}
		})
	}
}
