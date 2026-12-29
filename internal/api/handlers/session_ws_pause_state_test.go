package handlers

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// waitConfirmedPauseStates waits until the session's queued confirmed pause
// and resume results have been applied.
func waitConfirmedPauseStates(t *testing.T, h *PlaybackHandler, sessionID string) {
	t.Helper()
	h.realtimeResultMu.Lock()
	queue := h.realtimeResultQueues[sessionID]
	h.realtimeResultMu.Unlock()
	if queue == nil {
		return
	}
	select {
	case <-queue.done:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmed pause state was not applied")
	}
}

// actionScrobbler records what the watch provider is told, in order.
type actionScrobbler struct {
	mu      sync.Mutex
	actions []string
}

func (s *actionScrobbler) record(action string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actions = append(s.actions, action)
	return nil
}

func (s *actionScrobbler) told() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.actions)
}

func (s *actionScrobbler) ScrobbleStart(context.Context, watchsync.ScrobbleEvent) error {
	return s.record("start")
}

func (s *actionScrobbler) ScrobblePause(context.Context, watchsync.ScrobbleEvent) error {
	return s.record("pause")
}

func (s *actionScrobbler) ScrobbleStop(context.Context, watchsync.ScrobbleEvent) error {
	return s.record("stop")
}

// stalledSyncer holds the first session sync until released, like a database
// that does not answer.
type stalledSyncer struct {
	calls            atomic.Int32
	entered, release chan struct{}
}

func (s *stalledSyncer) SyncNow(context.Context) error {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
	}
	return nil
}

// A stop ends session authority even while applying a pause is blocked.
// Pending resume state is discarded; provider finalization still runs last.
func TestRealtimeConfirmedStopRevokesAuthorityBeforeProviderFinalization(t *testing.T) {
	file := &models.MediaFile{ID: 42, ContentID: "movie-1", Duration: 3600}
	sessionMgr := playback.NewSessionManager(0, 0)
	handler := newKeyedPlaybackHandler(sessionMgr, testPlaybackFileResolver{file: file})
	handler.CommandTracker = playback.NewCommandTracker()
	defer handler.CommandTracker.Close()
	scrobbler := &actionScrobbler{}
	handler.WatchScrobbler = scrobbler
	syncer := &stalledSyncer{release: make(chan struct{}), entered: make(chan struct{})}
	handler.SessionSyncer = syncer

	session, err := sessionMgr.StartSession(1, "profile-1", file.ID, playback.PlayDirect, false)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	release := sync.OnceFunc(func() { close(syncer.release) })
	defer func() { release(); waitConfirmedPauseStates(t, handler, session.ID) }()
	handler.rememberRealtimeCommand("cmd-pause", session.ID, playback.CommandPause, "")
	if err := handler.handleRealtimeClientMessage(nil, session.ID, realtimeResultMessage(t, session.ID, "cmd-pause", playback.RealtimeResultStatusCompleted)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-syncer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the pause was not applied")
	}
	reader := make(chan error, 1)
	go func() {
		for _, cmd := range []struct {
			id   string
			name playback.CommandName
		}{{"cmd-resume", playback.CommandUnpause}, {"cmd-stop", playback.CommandStop}} {
			handler.rememberRealtimeCommand(cmd.id, session.ID, cmd.name, "")
			if err := handler.handleRealtimeClientMessage(nil, session.ID, realtimeResultMessage(t, session.ID, cmd.id, playback.RealtimeResultStatusCompleted)); err != nil {
				reader <- err
				return
			}
		}
		reader <- nil
	}()
	select {
	case err := <-reader:
		if err != nil {
			t.Fatalf("handleRealtimeClientMessage: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the socket reader waited on the pause")
	}
	if _, err := sessionMgr.GetSession(session.ID); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("confirmed stop left the session live while the pause was blocked: %v", err)
	}

	if told := scrobbler.told(); len(told) != 0 {
		t.Errorf("provider finalization ran before the pause was applied: %v", told)
	}
	release()
	waitConfirmedPauseStates(t, handler, session.ID)
	if told := scrobbler.told(); !slices.Equal(told, []string{"stop"}) {
		t.Fatalf("the provider was told %v, want only the stop", told)
	}
	if _, err := sessionMgr.GetSession(session.ID); err == nil {
		t.Fatal("session still live after a confirmed stop")
	}
}

func TestRealtimeAndClientStopShareHistoryReceipt(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	userStore := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: userStore}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
	if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 1800}); err != nil {
		t.Fatal(err)
	}
	syncer := &stalledSyncer{release: make(chan struct{}), entered: make(chan struct{})}
	f.handler.SessionSyncer = syncer
	released := sync.OnceFunc(func() { close(syncer.release) })
	defer func() { released(); waitConfirmedPauseStates(t, f.handler, f.session.ID) }()
	f.handler.rememberRealtimeCommand("cmd-history-pause", f.session.ID, playback.CommandPause, "")
	if err := f.handler.handleRealtimeClientMessage(nil, f.session.ID, realtimeResultMessage(t, f.session.ID, "cmd-history-pause", playback.RealtimeResultStatusCompleted)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-syncer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the pause was not applied")
	}
	f.handler.rememberRealtimeCommand("cmd-history-stop", f.session.ID, playback.CommandStop, "")
	if err := f.handler.handleRealtimeClientMessage(nil, f.session.ID, realtimeResultMessage(t, f.session.ID, "cmd-history-stop", playback.RealtimeResultStatusCompleted)); err != nil {
		t.Fatal(err)
	}
	receipt, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 2, Position: new(1900.0)})
	if err != nil || receipt.HistoryID == "" {
		t.Fatalf("client stop receipt = %+v, %v", receipt, err)
	}
	released()
	waitConfirmedPauseStates(t, f.handler, f.session.ID)
	history, err := userStore.ListHistory(t.Context(), "profile-1", 10, 0)
	if err != nil || len(history) != 1 || history[0].ID != receipt.HistoryID {
		t.Fatalf("history = %+v, %v; want one receipt history row", history, err)
	}
	progress, err := userStore.GetProgress(t.Context(), "profile-1", "movie-1")
	if err != nil || progress == nil || progress.PositionSeconds != 1900 {
		t.Fatalf("final progress = %+v, %v; want client stop position 1900", progress, err)
	}
}

type progressPlanStore interface {
	playback.PlanStoreV3
	playback.ProgressStoreV3
}

// transientStopStore fails the first attempt read and the first stop CAS.
type transientStopStore struct {
	progressPlanStore
	reads, stops int
}

func (s *transientStopStore) GetAttempt(ctx context.Context, id string) (*playback.AttemptRecordV3, error) {
	s.reads++
	if s.reads == 1 {
		return nil, errors.New("transient attempt read failure")
	}
	return s.progressPlanStore.GetAttempt(ctx, id)
}

func (s *transientStopStore) StopAttemptWithMetadata(ctx context.Context, id, stopID string, final *playback.ProgressSampleV3, meta playback.StopMetadata) (playback.StopReceiptV3, bool, error) {
	s.stops++
	if s.stops == 1 {
		return playback.StopReceiptV3{}, false, errors.New("transient stop failure")
	}
	return s.progressPlanStore.StopAttemptWithMetadata(ctx, id, stopID, final, meta)
}

// The queued realtime finalizer is the stop's only finalizer; a transient
// store error must not leave the attempt live without history or the
// administrator's reason.
func TestRealtimeStopRetriesTransientStoreErrors(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	userStore := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: userStore}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
	if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 1800}); err != nil {
		t.Fatal(err)
	}
	store := &transientStopStore{progressPlanStore: f.handler.PlanStoreV3.(progressPlanStore)}
	f.handler.PlanStoreV3 = store
	admin := &recordingPlaybackAdminStore{}
	f.handler.AdminStore = admin
	f.handler.rememberRealtimeCommand("cmd-transient-stop", f.session.ID, playback.CommandStop, "House rules")
	if err := f.handler.handleRealtimeClientMessage(nil, f.session.ID, realtimeResultMessage(t, f.session.ID, "cmd-transient-stop", playback.RealtimeResultStatusCompleted)); err != nil {
		t.Fatal(err)
	}
	waitConfirmedPauseStates(t, f.handler, f.session.ID)
	history, err := userStore.ListHistory(t.Context(), "profile-1", 10, 0)
	if err != nil || len(history) != 1 {
		t.Fatalf("history = %+v, %v; want one stop row", history, err)
	}
	record, err := store.progressPlanStore.GetAttempt(t.Context(), f.session.ID)
	if err != nil || !attemptEndedByAdmin(record) {
		t.Fatalf("attempt = %+v, %v; want stopped by administrator", record, err)
	}
	want := playback.StopMetadata{Cause: playback.EndCauseAdminStop, Note: "House rules"}
	if len(admin.history) != 1 || admin.history[0].EndMetadata != want {
		t.Fatalf("admin history = %+v, want one row with %+v", admin.history, want)
	}
}
