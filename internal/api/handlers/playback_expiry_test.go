package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An expiry records the play's last accepted position as the resume point
// only when nothing has written the item's progress since the play's last
// report. A newer play that finished the item meanwhile keeps its result
// (#6122), and a play that reached the end still marks the item watched
// without moving it, also after the viewer cleared that resume point; a play
// whose own last write is missing still gets it. The rule
// holds whoever finishes the expiry: this server's reaper, or a later
// finalization of an expiry whose first finalizer died.
func TestExpiryLeavesProgressWrittenAfterTheSessionWentIdle(t *testing.T) {
	cases := []struct {
		name          string
		newerPlay     bool
		retried       bool
		finished      bool
		cleared       bool
		wantPosition  float64
		wantCompleted bool
	}{
		{name: "a newer play finished the item", newerPlay: true, wantPosition: 0, wantCompleted: true},
		{name: "a retried expiry after a newer play finished the item", newerPlay: true, retried: true, wantPosition: 0, wantCompleted: true},
		{name: "a newer play started over after the session finished", newerPlay: true, finished: true, wantPosition: 300, wantCompleted: true},
		{name: "the resume point was cleared after the session finished", newerPlay: true, finished: true, cleared: true, wantCompleted: true},
		{name: "no write since the session went idle", wantPosition: 900},
		{name: "a retried expiry with no write since", retried: true, wantPosition: 900},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newPlaybackServiceFixture(t)
			store := newPlaybackTestStore(t)
			f.handler.StoreProvider = testUserStoreProvider{store: store}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{
				ID: 100, ContentID: "movie-1", Duration: 3600,
			}}
			// The play's earlier report is stored; its last sample (900 s)
			// was accepted but its progress write never landed.
			if err := store.SetProgressAt(ctx, "profile-1", "movie-1", 600, 3600, false, time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			lastPosition := 900.0
			if tc.finished {
				lastPosition = 3500
			}
			progressStore := f.handler.PlanStoreV3.(playback.ProgressStoreV3)
			if _, err := progressStore.ApplyProgress(ctx, f.session.ID, playback.ProgressSampleV3{Sequence: 1, Position: lastPosition}); err != nil {
				t.Fatal(err)
			}
			f.session.Position = lastPosition
			f.session.LastActivityAt = time.Now()
			if tc.retried {
				// The expiry stopped the attempt, and its finalizer died
				// before recording the play.
				if _, _, err := progressStore.StopAttempt(ctx, f.session.ID, expiredStopID(f.session.ID), nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.newerPlay {
				writeNewerPlay(t, store, "profile-1", "movie-1", 3600, tc.finished, tc.cleared, time.Now().Add(time.Minute))
			}

			if tc.retried {
				f.handler.finishInterruptedNativeEnd(ctx, f.session.ID)
			} else {
				f.handler.expireSessionCopy(ctx, f.session)
			}

			record, err := f.handler.PlanStoreV3.GetAttempt(ctx, f.session.ID)
			if err != nil || record.StoppedAt == nil || record.StopID != expiredStopID(f.session.ID) {
				t.Fatalf("attempt not expired: %+v, %v", record, err)
			}
			progress, err := store.GetProgress(ctx, "profile-1", "movie-1")
			if err != nil || progress == nil {
				t.Fatalf("progress: %+v, %v", progress, err)
			}
			if progress.PositionSeconds != tc.wantPosition || progress.Completed != tc.wantCompleted {
				t.Fatalf("progress = %v s completed=%t, want %v s completed=%t",
					progress.PositionSeconds, progress.Completed, tc.wantPosition, tc.wantCompleted)
			}
			history, err := store.ListHistory(ctx, "profile-1", 10, 0)
			if err != nil || len(history) != 1 || history[0].Completed != tc.finished {
				t.Fatalf("the expired play's history row: %+v, %v", history, err)
			}
		})
	}
}

// Both devices report on one profile. The first retries after the second
// has sought backward, with and without a successful write of that seek.
func TestExpiryAfterHeartbeatReplay(t *testing.T) {
	for _, lost := range []bool{false, true} {
		store := newPlaybackTestStore(t)
		a, b := newPlaybackServiceFixture(t), newPlaybackServiceFixture(t)
		for _, f := range []*playbackServiceFixture{a, b} {
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
			f.handler.StoreProvider = testUserStoreProvider{store: store}
		}
		report := func(f *playbackServiceFixture, position float64) {
			t.Helper()
			if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: position}); err != nil {
				t.Fatal(err)
			}
		}
		report(a, 900)
		if lost {
			b.handler.StoreProvider = nil
		}
		report(b, 300)
		b.handler.StoreProvider = testUserStoreProvider{store: store}
		report(a, 900)
		// Recover the newer play first. Expiring it last would mask an
		// older replay that overwrote its saved position.
		for _, f := range []*playbackServiceFixture{b, a} {
			live, err := f.manager.GetSession(f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.handler.expireSessionCopy(f.ctx, live)
		}
		got, err := store.GetProgress(t.Context(), "profile-1", "movie")
		if err != nil || got == nil || got.PositionSeconds != 300 {
			t.Errorf("lost write %v: got %+v, %v; want the later seek to 300", lost, got, err)
		}
	}
}

func TestExpiryCompletesItsOwnHeartbeat(t *testing.T) {
	for _, action := range []string{"expiry", "replay"} {
		t.Run(action, func(t *testing.T) {
			f := newPlaybackServiceFixture(t)
			store := newPlaybackTestStore(t)
			f.handler.StoreProvider = testUserStoreProvider{store: store}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 1000}}
			if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 860}); err != nil {
				t.Fatal(err)
			}
			f.handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{"playback.watched_threshold": "85"}}
			if action == "replay" {
				if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 860}); err != nil {
					t.Fatal(err)
				}
			} else {
				live, err := f.manager.GetSession(f.session.ID)
				if err != nil {
					t.Fatal(err)
				}
				f.handler.expireSessionCopy(f.ctx, live)
			}
			got, err := store.GetProgress(t.Context(), "profile-1", "movie")
			if err != nil || got == nil || !got.Completed || got.PositionSeconds != 0 {
				t.Fatalf("got %+v, %v; want completed with no resume", got, err)
			}
		})
	}
}

// writeNewerPlay stores, at at, a newer play's progress on the item: another
// device finished it, or, after the expired session finished it, started it
// over at 300 s, then (cleared) removed that resume point a minute later.
func writeNewerPlay(t *testing.T, store userstore.UserStore, profileID, itemID string, duration float64, afterFinish, cleared bool, at time.Time) {
	t.Helper()
	position, completed := 0.0, true
	if afterFinish {
		position, completed = 300, false
	}
	if err := store.SetProgressAt(t.Context(), profileID, itemID, position, duration, completed, at); err != nil {
		t.Fatal(err)
	}
	if !cleared {
		return
	}
	if _, err := store.ClearResumePosition(t.Context(), profileID, itemID, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestExpiryWithoutSampleDoesNotReportCompletion(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	store := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
	observer := &recordingCompletionObserver{}
	f.handler.CompletionObserver = observer
	admin := &recordingPlaybackAdminStore{}
	f.handler.AdminStore = admin
	// The start position alone is past the threshold. Playback never reported.
	f.session.Position = 3500
	f.handler.expireSessionCopy(f.ctx, f.session)
	if len(admin.history) != 1 || admin.history[0].Completed {
		t.Errorf("admin history = %+v, want one incomplete play", admin.history)
	}
	history, err := store.ListHistory(f.ctx, "profile-1", 10, 0)
	if err != nil || len(history) != 1 || history[0].Completed || len(observer.calls) != 0 {
		t.Fatalf("history = %+v, %v, completion notifications = %v", history, err, observer.calls)
	}
}

type lostExpiryReplyStore struct{ progressPlanStore }

func (s lostExpiryReplyStore) StopAttempt(ctx context.Context, id, stopID string, final *playback.ProgressSampleV3) (playback.StopReceiptV3, bool, error) {
	receipt, first, err := s.progressPlanStore.StopAttempt(ctx, id, stopID, final)
	if first && err == nil {
		return playback.StopReceiptV3{}, false, errors.New("expiry reply lost")
	}
	return receipt, first, err
}

func TestExpiryLostReplyKeepsAcceptedSeek(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	store := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
	plans := f.handler.PlanStoreV3.(progressPlanStore)
	if _, err := plans.ApplyProgress(f.ctx, f.session.ID, playback.ProgressSampleV3{Sequence: 1, Position: 300}); err != nil {
		t.Fatal(err)
	}
	// The copy still serves requests but never saw the other server's seek.
	f.session.Position = 900
	f.session.LastActivityAt = time.Now()
	f.handler.PlanStoreV3 = lostExpiryReplyStore{plans}
	f.handler.expireSessionCopy(f.ctx, f.session)
	if _, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, PlaybackStopCommand{StopID: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetProgress(f.ctx, "profile-1", "movie")
	if err != nil || got == nil || got.PositionSeconds != 300 {
		t.Fatalf("resume after stop retry = %+v, %v; want 300", got, err)
	}
}

// Nothing says when an unreadable attempt last played, so its expiry records the
// play but leaves anything saved since it started.
func TestExpiryReadFailureKeepsANewerPoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		save func(ctx context.Context, store userstore.UserStore) error
		want float64
	}{
		{name: "another device", want: 1200, save: func(ctx context.Context, store userstore.UserStore) error {
			_, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "profile-1", MediaItemID: "movie", Position: 1200, Duration: 3600,
				Session: userstore.PlaybackSample{SessionID: "phone"}})
			return err
		}},
		{name: "a person's change", want: 1500, save: func(ctx context.Context, store userstore.UserStore) error {
			return store.SetProgress(ctx, "profile-1", "movie", 1500, 3600, userstore.ProgressThresholds{})
		}},
		{name: "marked unwatched", save: func(ctx context.Context, store userstore.UserStore) error {
			return store.ClearWatchedState(ctx, "profile-1", []string{"movie"}, time.Now().UTC())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackServiceFixture(t)
			store := newPlaybackTestStore(t)
			f.handler.StoreProvider = testUserStoreProvider{store: store}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
			f.handler.PlanStoreV3 = &failingReadsPlanStoreV3{MemoryPlanStoreV3: f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3)}
			f.session.StartedAt = time.Now().Add(-time.Minute)
			f.session.Position = 900
			if err := tc.save(f.ctx, store); err != nil {
				t.Fatal(err)
			}
			f.handler.expireSessionCopy(f.ctx, f.session)
			var position float64
			got, err := store.GetProgress(f.ctx, "profile-1", "movie")
			if got != nil {
				position = got.PositionSeconds
			}
			if err != nil || position != tc.want {
				t.Fatalf("resume point = %+v, %v, want %v", got, err, tc.want)
			}
			if tc.want == 0 {
				return
			}
			if history, err := store.ListHistory(f.ctx, "profile-1", 10, 0); err != nil || len(history) != 1 {
				t.Fatalf("history = %+v, %v, want the expired play", history, err)
			}
		})
	}
}

// A failed attempt read stopped nothing, and a play without a lifecycle row
// has no other end, so the expiry records the play from its own copy.
func TestExpiryReadFailureRecordsThePlay(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	store := newPlaybackTestStore(t)
	admin := &recordingPlaybackAdminStore{}
	f.handler.AdminStore = admin
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
	f.handler.PlanStoreV3 = &failingReadsPlanStoreV3{MemoryPlanStoreV3: f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3)}
	f.session.Position = 900
	f.handler.expireSessionCopy(f.ctx, f.session)
	got, err := store.GetProgress(f.ctx, "profile-1", "movie")
	if err != nil || got == nil || got.PositionSeconds != 900 {
		t.Fatalf("resume after expiry with the store unreadable = %+v, %v; want 900", got, err)
	}
	history, err := store.ListHistory(f.ctx, "profile-1", 10, 0)
	if err != nil || len(history) != 1 || len(admin.history) != 1 || admin.history[0].EndReason != PlaybackEndExpired {
		t.Fatalf("watch history = %+v, %v; admin history = %+v; want the expired play in both", history, err, admin.history)
	}
}
