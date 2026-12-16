package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// lifecycleTestStore is the admin store with a lifecycle that announces
// every start and wins every end.
type lifecycleTestStore struct {
	recordingPlaybackAdminStore
	seq int64
}

func (s *lifecycleTestStore) StartLifecycle(_ context.Context, start LifecycleStart) (LifecycleTransition, bool, error) {
	s.seq++
	return LifecycleTransition{SessionID: start.SessionID, Seq: s.seq, At: time.Now(), State: LifecyclePlaying, Started: true}, true, nil
}

func (s *lifecycleTestStore) SetLifecyclePaused(_ context.Context, id string, paused bool) (LifecycleTransition, bool, error) {
	s.seq++
	return LifecycleTransition{SessionID: id, Seq: s.seq, At: time.Now(), State: lifecycleState(paused)}, true, nil
}

func (s *lifecycleTestStore) ConfirmLifecyclePause(_ context.Context, id string, paused bool, _ int64) (LifecycleTransition, bool, error) {
	return s.SetLifecyclePaused(context.Background(), id, paused)
}

func (s *lifecycleTestStore) RecordEnd(ctx context.Context, entry AdminPlaybackHistoryEntry, _ string) (LifecycleTransition, bool, error) {
	s.seq++
	_ = s.RecordHistory(ctx, entry)
	return LifecycleTransition{SessionID: entry.SessionID, Seq: s.seq, At: time.Now(), State: LifecycleStopped, EndReason: entry.EndReason}, true, nil
}

type lifecycleTestViews struct{}

func (lifecycleTestViews) ReadAdminPlaybackSessions(context.Context, PlaybackSessionsQuery, string, int) ([]AdminPlaybackSessionView, error) {
	return nil, nil
}

func (lifecycleTestViews) ReadAdminPlaybackHistoryEntry(_ context.Context, id string) (*AdminPlaybackHistoryRow, error) {
	return &AdminPlaybackHistoryRow{SessionID: id}, nil
}

type lifecycleTestEncoder struct{}

func (lifecycleTestEncoder) EncodePlaybackLifecycleEvent(view PlaybackLifecycleEventView) any {
	return map[string]any{"seq": view.Transition.Seq, "state": view.Transition.State, "end_reason": view.Transition.EndReason, "history": view.History != nil}
}

// TestLifecycleEventsReachAdministratorsOnly covers what a session's start,
// pause, resume and end publish: one event each on the sessions channel,
// addressed to administrators only, with an id derived from its sequence
// number; the end carries the history its row recorded.
func TestLifecycleEventsReachAdministratorsOnly(t *testing.T) {
	hub := evt.NewHub("test", nil)
	events, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	mgr := playback.NewSessionManager(0, 0)
	h := newKeyedPlaybackHandler(mgr, testPlaybackFileResolver{file: &models.MediaFile{ID: 42, ContentID: "movie-1", Duration: 3600}})
	h.AdminStore = &lifecycleTestStore{}
	h.EventsHub, h.LifecycleViews, h.LifecycleEncoder = hub, lifecycleTestViews{}, lifecycleTestEncoder{}
	session, err := mgr.StartSession(1, "profile-1", 42, playback.PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.UpdateProgress(session.ID, 600, false); err != nil {
		t.Fatal(err)
	}

	mgr.AnnounceStart(context.Background(), session.ID, LifecycleFrontendJellyfin)
	mgr.ReportPause(context.Background(), session.ID, true)
	mgr.ReportPause(context.Background(), session.ID, false)
	if err := h.stopPlaybackSessionByID(context.Background(), session.ID, PlaybackEndStopped); err != nil {
		t.Fatal(err)
	}

	for i, want := range []string{LifecycleEventStarted, LifecycleEventPaused, LifecycleEventResumed, LifecycleEventStopped} {
		select {
		case env := <-events:
			if env.Channel != evt.ChannelSessions || env.Event != want || !env.AdminOnly || env.EventID != "playback-lifecycle:"+string(rune('1'+i)) {
				t.Fatalf("event %d = %s %s admin=%v id=%s; want %s to administrators", i, env.Channel, env.Event, env.AdminOnly, env.EventID, want)
			}
			if want == LifecycleEventStopped {
				var data map[string]any
				if err := json.Unmarshal(env.Data, &data); err != nil || data["end_reason"] != string(PlaybackEndStopped) || data["history"] != true {
					t.Fatalf("stop data = %s, %v", env.Data, err)
				}
			}
		case <-time.After(time.Second):
			t.Fatalf("no %s event", want)
		}
	}
}

// TestSweptEndRecordsTheAcceptedPosition covers a native session the sweep
// ends from its recorded facts after a seek back: the history takes the
// attempt's last accepted position, not the further one the shared row last
// saw.
func TestSweptEndRecordsTheAcceptedPosition(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 100}); err != nil {
		t.Fatal(err)
	}
	live := *f.session
	live.Position = 1000
	admin := &liveRowAdminStore{live: &live}
	f.handler.AdminStore = admin
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
	f.handler.endLifecycleFromFacts(context.Background(), nil, f.session.ID, PlaybackEndExpired, time.Now())
	if len(admin.history) != 1 || admin.history[0].EndPositionSeconds != 100 {
		t.Fatalf("admin history = %+v, want one row at the accepted 100", admin.history)
	}
}

// lockedPlaybackAdminStore records history written by an expiry goroutine.
type lockedPlaybackAdminStore struct {
	savedWatchAdminStore
	mu sync.Mutex
}

func (s *lockedPlaybackAdminStore) RecordHistory(_ context.Context, entry AdminPlaybackHistoryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = append(s.history, entry)
	return nil
}

func (s *lockedPlaybackAdminStore) DeleteSession(context.Context, string) error { return nil }

func (s *lockedPlaybackAdminStore) recorded() []AdminPlaybackHistoryEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AdminPlaybackHistoryEntry(nil), s.history...)
}

// A native session whose client keeps posting the same position, unpaused,
// is ended by the reaper once it has gone NoProgressSessionGrace without
// playback progress (#666). The expiry must not read its own reports as
// another replica's and drop the copy: not when the database clock runs ahead
// of this server's, not when a heartbeat has reached the row but not this copy,
// and not when the last report was a pause a remote resume has since ended.
func TestHeartbeatingSessionWithoutProgressIsEnded(t *testing.T) {
	for name, last := range map[string]func(*testing.T, *playbackServiceFixture, func(int64, bool)){
		"database clock ahead": func(_ *testing.T, f *playbackServiceFixture, heartbeat func(int64, bool)) {
			heartbeat(3, false)
			f.session.LastActivityAt = f.session.LastActivityAt.Add(-time.Second)
		},
		"heartbeat in flight": func(t *testing.T, f *playbackServiceFixture, _ func(int64, bool)) {
			store := f.handler.PlanStoreV3.(playback.ProgressStoreV3)
			if _, err := store.ApplyProgress(f.ctx, f.session.ID, playback.ProgressSampleV3{Sequence: 3, Position: 42}); err != nil {
				t.Fatal(err)
			}
		},
		"resumed remotely after its last report": func(t *testing.T, f *playbackServiceFixture, heartbeat func(int64, bool)) {
			heartbeat(3, true)
			if _, err := f.manager.SetPaused(f.session.ID, false, 3, nil); err != nil {
				t.Fatal(err)
			}
			f.session.LastPlaybackAt = f.session.PlanCommittedAt
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlaybackServiceFixture(t)
			admin := &lockedPlaybackAdminStore{}
			f.handler.AdminStore = admin
			f.handler.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
			f.handler.StreamDeny = relayStreamDeny(t)
			heartbeat := func(sequence int64, paused bool) {
				t.Helper()
				view, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: sequence, Position: 42, IsPaused: paused})
				if err != nil || view.Outcome != PlaybackOutcomeApplied {
					t.Fatalf("heartbeat %d = %+v, %v", sequence, view, err)
				}
			}
			heartbeat(1, false)
			stalled := time.Now().Add(-playback.NoProgressSessionGrace - time.Minute)
			f.session.LastPlaybackAt, f.session.PlanCommittedAt = stalled, stalled
			heartbeat(2, false)
			last(t, f, heartbeat)

			if expired := f.manager.CleanStale(); len(expired) != 1 {
				t.Fatalf("reaped %d sessions, want the one reporting the same position", len(expired))
			}
			deadline := time.Now().Add(5 * time.Second)
			for len(admin.recorded()) == 0 {
				if time.Now().After(deadline) {
					record, err := f.handler.PlanStoreV3.GetAttempt(context.Background(), f.session.ID)
					if err != nil {
						t.Fatalf("expiry recorded no end; attempt: %v", err)
					}
					t.Fatalf("expiry recorded no end; attempt stopped_at=%v stop_id=%q", record.StoppedAt, record.StopID)
				}
				time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls observable state: the recorded end
			}
			if history := admin.recorded(); len(history) != 1 || history[0].EndReason != PlaybackEndExpired {
				t.Fatalf("history = %+v, want one expired end", history)
			}
			record, err := f.handler.PlanStoreV3.GetAttempt(context.Background(), f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if record.StoppedAt == nil || record.StopID != stalledStopID(f.session.ID) {
				t.Fatalf("attempt stopped_at=%v stop_id=%q, want it stopped under the stalled stop id", record.StoppedAt, record.StopID)
			}
			if !f.handler.StreamDeny.Denied(context.Background(), f.session.ID) {
				t.Fatal("expiry did not deny the session's stream tokens")
			}
		})
	}
}

// endingStore is a plan store whose shared progress ends every stalled play.
type endingStore struct {
	*playback.MemoryPlanStoreV3
}

func (endingStore) SaveProgress(context.Context, map[string]time.Duration) (map[string]bool, error) {
	return nil, nil
}

func (endingStore) ProgressAges(context.Context, []string) (map[string]time.Duration, error) {
	return nil, nil
}

func (s endingStore) ExpireStalled(ctx context.Context, sessionID, stopID string) (bool, error) {
	_, _, err := s.StopAttempt(ctx, sessionID, stopID, nil)
	return err == nil, err
}

// The shared store's answer on a stalled copy is final: the play it ended gets
// its one expired end and loses its tokens, even though the last report makes
// the copy look like another server's is newer, and its player's next report is
// told to leave (410) rather than start over.
func TestStalledPlayTheStoreEndedIsFinished(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	admin := &lockedPlaybackAdminStore{}
	// Another replica measured the play and saved its watch before the stall.
	start := time.Now().Add(-time.Hour)
	admin.watch.Observe(0, false, start)
	admin.watch.Observe(42, false, start.Add(42*time.Second))
	f.handler.AdminStore = admin
	f.handler.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
	f.handler.StreamDeny = relayStreamDeny(t)
	plans := f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3)
	record, err := plans.GetAttempt(t.Context(), f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	record.CurrentPlanID = "new-plan"
	record.CurrentPlan.SelectedTracks.Audio = &playback.TrackIdentityV3{Index: new(2)}
	plans.ReplaceAttempt(t.Context(), *record)
	f.handler.UseSharedPlanStore(endingStore{plans})
	if err := f.manager.TouchActivity(f.session.ID); err != nil {
		t.Fatal(err)
	}
	store := f.handler.PlanStoreV3.(playback.ProgressStoreV3)
	if _, err := store.ApplyProgress(t.Context(), f.session.ID, playback.ProgressSampleV3{Sequence: 1, Position: 42}); err != nil {
		t.Fatal(err)
	}
	stalled := time.Now().Add(-playback.NoProgressSessionGrace - time.Minute)
	f.session.LastPlaybackAt, f.session.PlanCommittedAt = stalled, stalled
	expired := f.manager.CleanStale()
	if len(expired) != 1 {
		t.Fatalf("removed %d copies, want the stalled one", len(expired))
	}
	// The expire hook already runs this in the background; a second run must
	// change nothing more.
	f.handler.expireSessionCopy(t.Context(), expired[0])
	deadline := time.Now().Add(5 * time.Second)
	for len(admin.recorded()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the ended play recorded no end")
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls observable state: the recorded end
	}
	history := admin.recorded()
	if len(history) != 1 || history[0].EndReason != PlaybackEndExpired {
		t.Fatalf("history = %+v, want one expired end", history)
	}
	if history[0].Watch.PlayedSeconds != 42 {
		t.Errorf("lost the other replica's watch: %+v", history[0].Watch)
	}
	if audio := history[0].AudioTrackIndex; audio == nil || *audio != 2 {
		t.Error("history did not use the committed audio track")
	}
	if !f.handler.StreamDeny.Denied(t.Context(), f.session.ID) {
		t.Fatal("the ended play kept its tokens")
	}
	_, err = f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 2, Position: 42})
	assertPlaybackOperationError(t, err, http.StatusGone, "playback_session_ended")
	requireEndedReason(t, err, PlaybackEndedReasonNoProgress)
}

// A replica can receive a stop before the reaper on another server finishes
// the stalled end. Its live copy may never have seen a progress report.
func TestReplayedStalledStopUsesSavedWatch(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	admin := &savedWatchAdminStore{}
	start := time.Now().Add(-time.Hour)
	admin.watch.Observe(0, false, start)
	admin.watch.Observe(42, false, start.Add(42*time.Second))
	f.handler.AdminStore = admin
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
	store := f.handler.PlanStoreV3.(playback.ProgressStoreV3)
	stopID := stalledStopID(f.session.ID)
	if _, _, err := store.StopAttempt(t.Context(), f.session.ID, stopID, &playback.ProgressSampleV3{Sequence: 1, Position: 42}); err != nil {
		t.Fatal(err)
	}
	view, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, PlaybackStopCommand{StopID: uuid.NewString()})
	if err != nil || view.Outcome != PlaybackOutcomeReplayed || view.StopID != stopID {
		t.Fatalf("replayed stop = %+v, err=%v", view, err)
	}
	if len(admin.history) != 1 || admin.history[0].Watch.PlayedSeconds != 42 {
		t.Fatalf("replay lost the saved watch: %+v", admin.history)
	}
}
