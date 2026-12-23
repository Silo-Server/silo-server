package playback

import (
	"context"
	"errors"
	"slices"
	"strconv"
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

// The shared store decides without this manager's lock, so a response can open
// meanwhile. The play it ended is over all the same: its copy goes, and the
// response stops with it.
func TestEndedStalledPlayStopsAResponseThatJustOpened(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayRemux)
	var stopped <-chan struct{}
	useSharedProgress(manager, &fakeSharedProgress{ended: true, onAsk: func() {
		if err := manager.BeginTransport(session.ID); err != nil {
			t.Error(err)
		}
		stopped, _ = manager.WatchTransportStop(session.ID)
	}})
	stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
	if err := manager.TouchActivity(session.ID); err != nil {
		t.Fatal(err)
	}
	if expired := manager.CleanStale(); len(expired) != 1 {
		t.Fatalf("removed %d copies, want the ended play's", len(expired))
	}
	select {
	case <-stopped:
	default:
		t.Fatal("the response was not stopped")
	}
}

// A Jellyfin segment relayed by a server that holds no copy of the session is
// still the play's progress, or another server's copy, kept in contact by the
// client's pings, would end it. The same segments again are not.
func TestMediaForASessionHeldElsewhereIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(0, 0)
		store := &fakeSharedProgress{}
		useSharedProgress(manager, store)
		const id = "held-elsewhere"
		deliver := func() (saves int) {
			for segment := range 2 {
				manager.TouchPlayback(id, segment)
			}
			store.saved = nil
			manager.CleanStale()
			return len(store.saved)
		}
		if deliver() != 1 || store.saved[0][id] != 0 {
			t.Fatalf("saved %v, want the media now", store.saved)
		}
		time.Sleep(NoProgressSessionGrace) //nolint:forbidigo // synctest's fake clock
		if deliver() != 0 {
			t.Fatalf("saved %v for repeated segments, want nothing", store.saved)
		}
		time.Sleep(unheldProgressWindow + time.Second) //nolint:forbidigo // synctest's fake clock
		manager.CleanStale()
		if len(manager.unheld) != 0 {
			t.Fatalf("still tracking %d sessions with no media", len(manager.unheld))
		}
	})
}

// Native plays in contact are asked about, paused or not: the store judges a
// pause by the attempt's last sample, since this copy's can be stale. Plays
// whose contact stopped and Jellyfin plays have their own checks, so those must
// not be asked.
func TestSharedProgressIsAskedAboutNativePlaysInContact(t *testing.T) {
	manager := NewSessionManager(0, 0)
	store := &fakeSharedProgress{}
	useSharedProgress(manager, store)
	playing := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	paused := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	compat := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	compat.IsJellyfinCompat = true
	quiet := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	for _, session := range []*Session{playing, paused, compat, quiet} {
		stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
	}
	if err := manager.UpdateProgress(playing.ID, 43, false); err != nil {
		t.Fatal(err)
	}
	if err := manager.UpdateProgress(paused.ID, 43, true); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	quiet.LastActivityAt = time.Now().Add(-2 * DefaultActiveSessionGrace)
	manager.mu.Unlock()

	manager.CleanStale()
	if len(store.asked) != 2 || !slices.Contains(store.asked, playing.ID+" stop") || !slices.Contains(store.asked, paused.ID+" stop") {
		t.Fatalf("asked about %v, want the playing and the paused play", store.asked)
	}
	for _, kept := range []*Session{playing, paused} {
		if _, err := manager.GetSession(kept.ID); err != nil {
			t.Fatalf("play %s was removed though the store kept it: %v", kept.ID, err)
		}
	}
	if _, err := manager.GetSession(quiet.ID); err == nil {
		t.Fatal("the play whose contact stopped was kept")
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

// What a node served a client without sending new media, such as a playlist,
// is contact: it keeps the session but does not hold its stream slot. This
// server asks about a stalled session even when it does not know that a node
// serves it, and shares the media it finds.
func TestNodeContactIsNotPlaybackProgress(t *testing.T) {
	manager := NewSessionManager(1, 0)
	store := &fakeSharedProgress{}
	useSharedProgress(manager, store)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
	delivery := NodeDelivery{Contact: time.Now()}
	manager.SetDeliveryActivityReader(func(context.Context, []Session) (map[string]NodeDelivery, error) {
		return map[string]NodeDelivery{session.ID: delivery}, nil
	})
	stalled := progressClock(manager, session.ID)
	manager.CleanStale()
	if got := progressClock(manager, session.ID); !got.Equal(stalled) || len(store.saved) != 0 {
		t.Fatalf("contact moved the progress clock from %v to %v, saved %v", stalled, got, store.saved)
	}
	delivery.Media = time.Now().Add(-time.Second)
	manager.CleanStale()
	if got := progressClock(manager, session.ID); !got.Equal(delivery.Media) || len(store.saved) != 1 {
		t.Fatalf("progress clock = %v, want the media's %v saved once, not %v", got, delivery.Media, store.saved)
	}
}

// Reports on another server can keep the attempt alive after this server
// drops its idle copy. Rebuilding it must not turn a retry into progress.
func TestRepeatedSegmentAfterIdleReconstruction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(0, 0)
		store := &fakeSharedProgress{}
		useSharedProgress(manager, store)
		session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
		manager.TouchPlayback(session.ID, 7)
		manager.CleanStale()
		time.Sleep(3 * time.Minute) //nolint:forbidigo // synctest advances the local idle clock
		if expired := manager.CleanStale(); len(expired) != 1 {
			t.Fatal("local copy did not expire")
		}
		_, err := manager.RegisterReconstructedWithLimits(t.Context(), &Session{
			ID: session.ID, UserID: 1, PlayMethod: PlayTranscode, LastPlaybackAt: session.LastPlaybackAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		manager.TouchPlayback(session.ID, 7)
		manager.CleanStale()
		if len(store.saved) != 1 {
			t.Fatalf("same segment saved as fresh progress after reconstruction: %v", store.saved)
		}
		manager.TouchPlayback(session.ID, 8)
		manager.CleanStale()
		if len(store.saved) != 2 {
			t.Fatal("new segment did not advance progress")
		}
	})
}

// A Jellyfin client can keep reporting to one server while another relays
// the media without holding a copy. The holder must still count the play.
func TestSharedMediaKeepsHeldStreamSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(1, 0)
		store := &fakeSharedProgress{age: time.Minute}
		useSharedProgress(manager, store)
		session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
		session.IsJellyfinCompat = true
		sweep := func() {
			time.Sleep(NoProgressSlotGrace) //nolint:forbidigo // simulated time without local delivery
			if err := manager.TouchActivity(session.ID); err != nil {
				t.Fatal(err)
			}
			manager.CleanStale()
		}
		sweep()
		if got := manager.ActiveCount(1); got != 1 {
			t.Fatalf("held streams with recent delivery on another server = %d, want 1", got)
		}
		store.age += NoProgressSlotGrace
		sweep()
		if got := manager.ActiveCount(1); got != 0 || len(store.saved) != 0 {
			t.Fatalf("after delivery stopped: held streams = %d, echoed progress = %v", got, store.saved)
		}
	})
}

// A large sweep must still refresh plays beyond the first page.
func TestSharedProgressReadsBoundedBatches(t *testing.T) {
	manager := NewSessionManager(0, 0)
	useSharedProgress(manager, &fakeSharedProgress{age: time.Minute, maxRead: 256})
	now := time.Now()
	for i := range 513 {
		id := strconv.Itoa(i)
		manager.sessions[id] = &Session{ID: id, LastPlaybackAt: now.Add(-NoProgressSlotGrace)}
	}
	manager.refreshSharedProgress()
	for id, s := range manager.sessions {
		if s.LastPlaybackAt.Before(now.Add(-time.Minute)) {
			t.Fatalf("session %s lost its slot despite recent shared progress", id)
		}
	}
}
