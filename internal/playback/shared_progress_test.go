package playback

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// fakeSharedProgress stands in for the store every server shares.
type fakeSharedProgress struct {
	ended   bool
	err     error
	asked   []string
	saved   []map[string]time.Duration
	saveErr error
	age     time.Duration
	maxRead int
	onAsk   func()
}

func (f *fakeSharedProgress) SaveProgress(_ context.Context, ages map[string]time.Duration) (map[string]bool, error) {
	f.saved = append(f.saved, ages)
	saved := make(map[string]bool, len(ages))
	for id := range ages {
		saved[id] = true
	}
	return saved, f.saveErr
}

func (f *fakeSharedProgress) ExpireStalled(_ context.Context, sessionID, stopID string) (bool, error) {
	f.asked = append(f.asked, sessionID+" "+stopID)
	if f.onAsk != nil {
		f.onAsk()
	}
	return f.ended, f.err
}

func (f *fakeSharedProgress) ProgressAges(_ context.Context, ids []string) (map[string]time.Duration, error) {
	if f.maxRead > 0 && len(ids) > f.maxRead {
		return nil, errors.New("progress read exceeds batch limit")
	}
	ages := make(map[string]time.Duration)
	if f.age > 0 {
		for _, id := range ids {
			ages[id] = f.age
		}
	}
	return ages, f.err
}

func useSharedProgress(manager *SessionManager, store SharedProgressStore) {
	manager.SetSharedProgress(store, func(string) string { return "stop" })
}

// A server's own copy only suggests that a stalled play ends. The shared store
// decides. Every other answer keeps the copy, which may be the play's only one:
// progress on another server, and a store or node deliveries that cannot be
// read.
func TestSharedProgressDecidesWhetherAStalledPlayEnds(t *testing.T) {
	failed := errors.New("unavailable")
	for name, tc := range map[string]struct {
		store       fakeSharedProgress
		deliveryErr error
		asked       int
		removed     bool
	}{
		"no progress anywhere":   {store: fakeSharedProgress{ended: true}, asked: 1, removed: true},
		"progress elsewhere":     {asked: 1},
		"store unavailable":      {store: fakeSharedProgress{err: failed}, asked: 1},
		"deliveries unavailable": {store: fakeSharedProgress{ended: true}, deliveryErr: failed},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			store := tc.store
			useSharedProgress(manager, &store)
			manager.SetDeliveryActivityReader(func(context.Context, []Session) (map[string]NodeDelivery, error) {
				return nil, tc.deliveryErr
			})
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
			if err := manager.TouchActivity(session.ID); err != nil {
				t.Fatal(err)
			}
			expired := manager.CleanStale()
			if len(store.asked) != tc.asked || tc.asked == 1 && store.asked[0] != session.ID+" stop" {
				t.Fatalf("asked the shared store %v, want %d questions about this session", store.asked, tc.asked)
			}
			if (len(expired) == 1) != tc.removed || tc.removed && !expired[0].ExpiredStalled {
				t.Fatalf("removed %+v, want removed=%v", expired, tc.removed)
			}
		})
	}
}

// Media reaching a client keeps the play's shared progress fresh for as long as
// it flows: the first delivery is saved at the next sweep, later ones at most
// every progressSaveInterval, the last one is not lost, and a failed save is
// retried. Reports are never saved as progress.
func TestProgressIsSavedForOtherServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(0, 0)
		store := &fakeSharedProgress{}
		useSharedProgress(manager, store)
		session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
		wait := func(d time.Duration) { time.Sleep(d) } //nolint:forbidigo // synctest's fake clock
		savedAge := func(want time.Duration) {
			t.Helper()
			manager.CleanStale()
			if len(store.saved) != 1 {
				t.Fatalf("saved %v, want one save", store.saved)
			}
			if got := store.saved[0][session.ID]; got != want {
				t.Fatalf("saved progress %v old, want %v", got, want)
			}
			store.saved = nil
		}
		notSaved := func() {
			t.Helper()
			manager.CleanStale()
			if len(store.saved) != 0 {
				t.Fatalf("saved %v, want nothing", store.saved)
			}
		}

		notSaved()
		if err := manager.UpdateProgressSample(session.ID, ProgressSampleV3{Sequence: 1, Position: 10}); err != nil {
			t.Fatal(err)
		}
		notSaved()
		deliver := func() {
			t.Helper()
			manager.TouchPlayback(session.ID, WholeStream)
		}
		deliver()
		wait(5 * time.Second)
		savedAge(5 * time.Second)
		deliver()
		notSaved()
		wait(progressSaveInterval)
		store.saveErr = errors.New("unavailable")
		savedAge(progressSaveInterval)
		store.saveErr = nil
		wait(time.Second)
		savedAge(progressSaveInterval + time.Second)
		notSaved()

		if err := manager.UpdateProgress(session.ID, 20, false); err != nil {
			t.Fatal(err)
		}
		wait(progressSaveInterval)
		notSaved()
	})
}

// A rebuilt copy starts from the play's shared progress, so rebuilding a stuck
// play's copy does not give it another half hour.
func TestRebuiltCopyStartsFromSharedProgress(t *testing.T) {
	manager := NewSessionManager(1, 0)
	useSharedProgress(manager, &fakeSharedProgress{ended: true, age: time.Hour})
	card := NewDirectRecipeCard("11111111-1111-4111-8111-111111111111", 1, "profile", 1)
	session, err := (&TranscodeManager{Sessions: manager}).ReconstructSessionWithError(t.Context(), card.SessionID, 1, card)
	if err != nil || session == nil {
		t.Fatalf("rebuild = %v, %v", session, err)
	}
	if got := time.Since(progressClock(manager, session.ID)); got < time.Hour {
		t.Fatalf("the rebuilt copy's progress is %v old, want the shared hour", got)
	}
	if expired := manager.CleanStale(); len(expired) != 1 {
		t.Fatalf("expired %d copies, want the stuck one", len(expired))
	}
}
