package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// resumeOrderDevice is one device playing the shared movie on its own session.
type resumeOrderDevice struct {
	*playbackServiceFixture
	t        *testing.T
	sequence int64
}

func (d *resumeOrderDevice) report(position float64, paused bool) {
	d.t.Helper()
	d.sequence++
	if _, err := d.handler.ApplyProgressV2(d.ctx, d.caller, d.session.ID, PlaybackProgressCommand{Sequence: d.sequence, Position: position, IsPaused: paused}); err != nil {
		d.t.Fatal(err)
	}
}

func (d *resumeOrderDevice) stop(position float64) {
	d.t.Helper()
	d.sequence++
	if _, err := d.handler.StopPlaybackV2(d.ctx, d.caller, d.session.ID, PlaybackStopCommand{StopID: uuid.NewString(), Sequence: d.sequence, Position: &position, IsPaused: true}); err != nil {
		d.t.Fatal(err)
	}
}

// Two devices play one movie on one profile. The one that was playing most
// recently keeps the resume point, whichever stop or heartbeat arrives last.
func TestMostRecentlyPlayingDeviceKeepsTheResumePoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		play      func(tv, phone *resumeOrderDevice)
		want      float64
		completed bool
		plays     int
	}{
		{name: "late stop", play: func(tv, phone *resumeOrderDevice) {
			tv.report(300, false)
			phone.report(600, false)
			tv.stop(310)
		}, want: 600, plays: 1},
		{name: "late stop that finishes", play: func(tv, phone *resumeOrderDevice) {
			tv.report(3400, false)
			phone.report(600, false)
			tv.stop(3550)
		}, want: 600, completed: true, plays: 1},
		{name: "stop without a heartbeat counts from its start", play: func(tv, phone *resumeOrderDevice) {
			phone.report(600, false)
			tv.stop(200)
		}, want: 600, plays: 1},
		{name: "paused device keeps reporting", play: func(tv, phone *resumeOrderDevice) {
			tv.report(300, false)
			tv.report(300, true)
			phone.report(600, false)
			tv.report(300, true)
			tv.stop(300)
		}, want: 600, plays: 1},
		{name: "going back to the first device", play: func(tv, phone *resumeOrderDevice) {
			tv.report(300, false)
			tv.report(300, true)
			phone.report(600, false)
			phone.stop(610)
			tv.report(305, false)
			tv.stop(320)
		}, want: 320, plays: 2},
		{name: "seeking while paused", play: func(tv, phone *resumeOrderDevice) {
			tv.report(300, true)
			phone.report(600, false)
			tv.report(900, true)
		}, want: 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newPlaybackTestStore(t)
			device := func() *resumeOrderDevice {
				f := newPlaybackServiceFixture(t)
				f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
				f.handler.StoreProvider = testUserStoreProvider{store: store}
				return &resumeOrderDevice{playbackServiceFixture: f, t: t}
			}
			tc.play(device(), device())
			got, err := store.GetProgress(t.Context(), "profile-1", "movie")
			if err != nil || got == nil {
				t.Fatalf("progress = %+v, %v", got, err)
			}
			if got.PositionSeconds != tc.want || got.Completed != tc.completed {
				t.Errorf("resume point %v completed=%t, want %v completed=%t", got.PositionSeconds, got.Completed, tc.want, tc.completed)
			}
			history, err := store.ListHistory(t.Context(), "profile-1", 10, 0)
			if err != nil || len(history) != tc.plays {
				t.Errorf("history = %+v, %v, want %d plays", history, err, tc.plays)
			}
		})
	}
}

// A change a person makes during a play does not hold the stop back.
func TestStopAppliesAfterAPersonsChange(t *testing.T) {
	store := newPlaybackTestStore(t)
	f := newPlaybackServiceFixture(t)
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	tv := &resumeOrderDevice{playbackServiceFixture: f, t: t}
	tv.report(300, false)
	if err := store.SetProgress(t.Context(), "profile-1", "movie", 1200, 3600, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	tv.stop(310)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie"); err != nil || got == nil || got.PositionSeconds != 310 {
		t.Fatalf("resume point = %+v, %v, want the stop's 310", got, err)
	}
}

// A paused client repeats its position. That doesn't undo marking the item
// unwatched, and playing on saves again.
func TestRepeatedPauseKeepsAnItemUnwatched(t *testing.T) {
	store := newPlaybackTestStore(t)
	f := newPlaybackServiceFixture(t)
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	tv := &resumeOrderDevice{playbackServiceFixture: f, t: t}
	tv.report(300, false)
	tv.report(300, true)
	if err := store.ClearWatchedState(t.Context(), "profile-1", []string{"movie"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	tv.report(300, true)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie"); err != nil || got != nil {
		t.Fatalf("resume point = %+v, %v, want none", got, err)
	}
	tv.report(305, false)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie"); err != nil || got == nil || got.PositionSeconds != 305 {
		t.Fatalf("resume point = %+v, %v, want 305", got, err)
	}
}

// During an upgrade an older server can accept a stop that a newer one finishes.
// Its receipt doesn't say when the session last played.
func TestStopSealedByAnOlderServerKeepsTheNewerPoint(t *testing.T) {
	store := newPlaybackTestStore(t)
	device := func() *resumeOrderDevice {
		f := newPlaybackServiceFixture(t)
		f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
		f.handler.StoreProvider = testUserStoreProvider{store: store}
		return &resumeOrderDevice{playbackServiceFixture: f, t: t}
	}
	tv, phone := device(), device()
	tv.report(300, false)
	phone.report(600, false)
	attempts := tv.handler.PlanStoreV3.(playback.ProgressStoreV3)
	receipt, _, err := attempts.StopAttempt(t.Context(), tv.session.ID, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 2, Position: 310}, playback.StopMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	receipt.PlayedAt = time.Time{}
	record, err := tv.handler.PlanStoreV3.GetAttempt(t.Context(), tv.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final := tv.handler.finalizeStopV2(tv.ctx, attempts, record, tv.session.ID, receipt); final.HistoryID == "" {
		t.Fatalf("stop recorded no history: %+v", final)
	}
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie"); err != nil || got == nil || got.PositionSeconds != 600 {
		t.Fatalf("resume point = %+v, %v, want the phone's 600", got, err)
	}
}
