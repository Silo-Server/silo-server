package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type compatScrobbleCall struct {
	action string
	event  watchsync.ScrobbleEvent
}

// recordingCompatWatchScrobbler records scrobbles. Recovery can deliver stops
// in parallel, so calls are appended under mu; tests read calls once the
// delivery they wait for has finished.
type recordingCompatWatchScrobbler struct {
	mu    sync.Mutex
	calls []compatScrobbleCall
}

func (s *recordingCompatWatchScrobbler) record(action string, event watchsync.ScrobbleEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, compatScrobbleCall{action: action, event: event})
}

type channelCompatWatchScrobbler struct {
	stopEvents chan watchsync.ScrobbleEvent
	failStops  int
}

type terminalReleaseObservingStore struct {
	CompatPlaybackStore
	releases chan struct{}
}

type poisonBatchCompatWatchScrobbler struct {
	deliverableSessionID string
	stopCalls            atomic.Int32
}

type confirmingCompatWatchScrobbler struct {
	confirmedErr    error
	confirmedCalls  int
	normalStopCalls int
}

type cancelingErrorFileResolver struct {
	cancel context.CancelFunc
	err    error
}

func (r cancelingErrorFileResolver) GetByID(context.Context, int) (*models.MediaFile, error) {
	r.cancel()
	return nil, r.err
}

func (*poisonBatchCompatWatchScrobbler) ScrobbleStart(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (*poisonBatchCompatWatchScrobbler) ScrobblePause(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (s *poisonBatchCompatWatchScrobbler) ScrobbleStop(_ context.Context, event watchsync.ScrobbleEvent) error {
	s.stopCalls.Add(1)
	if event.PlaybackSessionID != s.deliverableSessionID {
		return errors.New("poison terminal event")
	}
	return nil
}

func (s *poisonBatchCompatWatchScrobbler) ScrobbleStopConfirmed(ctx context.Context, event watchsync.ScrobbleEvent) error {
	return s.ScrobbleStop(ctx, event)
}

func (*confirmingCompatWatchScrobbler) ScrobbleStart(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (*confirmingCompatWatchScrobbler) ScrobblePause(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (s *confirmingCompatWatchScrobbler) ScrobbleStop(context.Context, watchsync.ScrobbleEvent) error {
	s.normalStopCalls++
	return nil
}

func (s *confirmingCompatWatchScrobbler) ScrobbleStopConfirmed(context.Context, watchsync.ScrobbleEvent) error {
	s.confirmedCalls++
	return s.confirmedErr
}

func (s *channelCompatWatchScrobbler) ScrobbleStart(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (s *channelCompatWatchScrobbler) ScrobblePause(context.Context, watchsync.ScrobbleEvent) error {
	return nil
}

func (s *channelCompatWatchScrobbler) ScrobbleStop(_ context.Context, event watchsync.ScrobbleEvent) error {
	if s.failStops > 0 {
		s.failStops--
		return errors.New("queue unavailable")
	}
	s.stopEvents <- event
	return nil
}

func (s *channelCompatWatchScrobbler) ScrobbleStopConfirmed(ctx context.Context, event watchsync.ScrobbleEvent) error {
	return s.ScrobbleStop(ctx, event)
}

func (s *terminalReleaseObservingStore) ReleaseTerminalClaim(
	id string,
	compatToken string,
	claimUntil time.Time,
	claimVersion int64,
	fallbackSent bool,
) {
	s.CompatPlaybackStore.ReleaseTerminalClaim(id, compatToken, claimUntil, claimVersion, fallbackSent)
	s.releases <- struct{}{}
}

func (s *recordingCompatWatchScrobbler) ScrobbleStart(_ context.Context, event watchsync.ScrobbleEvent) error {
	s.record("start", event)
	return nil
}

func (s *recordingCompatWatchScrobbler) ScrobblePause(_ context.Context, event watchsync.ScrobbleEvent) error {
	s.record("pause", event)
	return nil
}

func (s *recordingCompatWatchScrobbler) ScrobbleStop(_ context.Context, event watchsync.ScrobbleEvent) error {
	s.record("stop", event)
	return nil
}

func (s *recordingCompatWatchScrobbler) ScrobbleStopConfirmed(ctx context.Context, event watchsync.ScrobbleEvent) error {
	return s.ScrobbleStop(ctx, event)
}

func TestHandlePlaybackReportScrobblesPauseAndResumeTransitions(t *testing.T) {
	handler, mgr, _, sourceID := newReportLivenessHandler("upstream-1", true)
	scrobbler := &recordingCompatWatchScrobbler{}
	handler.WatchScrobbler = scrobbler
	mgr.sessions["upstream-1"].UserID = 7
	mgr.sessions["upstream-1"].ProfileID = "profile-1"
	mgr.sessions["upstream-1"].MediaFileID = 42

	post := func(paused bool, ticks int64) {
		body := strings.NewReader(`{"PlaySessionId":"play-1","MediaSourceId":"` + sourceID +
			`","PositionTicks":` + strconv.FormatInt(ticks, 10) + `,"IsPaused":` + strconv.FormatBool(paused) + `}`)
		req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", body)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
			&Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"}))
		rec := httptest.NewRecorder()
		handler.HandleSessionPlayingProgress(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	post(true, 600_000_000)
	post(true, 700_000_000)
	post(false, 800_000_000)

	if len(scrobbler.calls) != 2 {
		t.Fatalf("scrobble calls = %+v, want pause and resume only", scrobbler.calls)
	}
	if scrobbler.calls[0].action != "pause" || scrobbler.calls[0].event.PositionSeconds != 60 {
		t.Fatalf("pause call = %+v", scrobbler.calls[0])
	}
	if scrobbler.calls[1].action != "start" || scrobbler.calls[1].event.PositionSeconds != 80 {
		t.Fatalf("resume call = %+v", scrobbler.calls[1])
	}
}

type resumeScrobbleFixture struct {
	handler   *PlaybackHandler
	mgr       *testCompatSessionManager
	scrobbler *recordingCompatWatchScrobbler
	session   *Session
	source    PlaybackMediaSource
}

// newResumeScrobbleFixture builds a compat play whose upstream session does
// not exist yet, so the first stream request creates it and emits the start.
func newResumeScrobbleFixture(initialSeekSeconds float64) *resumeScrobbleFixture {
	codec := NewResourceIDCodec()
	source := testCompatSource(codec, testCompatVersion())
	source.FileID = 42
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:                 "play-1",
		CompatToken:        "token-1",
		ItemID:             "movie-1",
		InitialSeekSeconds: initialSeekSeconds,
		MediaSources:       []PlaybackMediaSource{source},
	})
	mgr := &testCompatSessionManager{}
	scrobbler := &recordingCompatWatchScrobbler{}
	return &resumeScrobbleFixture{
		handler: &PlaybackHandler{
			codec: codec, playbackStore: store, sessionMgr: mgr, WatchScrobbler: scrobbler,
		},
		mgr:       mgr,
		scrobbler: scrobbler,
		session:   &Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"},
		source:    source,
	}
}

func (f *resumeScrobbleFixture) startStream(t *testing.T) {
	t.Helper()
	if _, err := f.handler.ensureUpstreamPlayback(context.Background(), f.session, "play-1", f.source, "direct"); err != nil {
		t.Fatalf("ensureUpstreamPlayback: %v", err)
	}
}

func (f *resumeScrobbleFixture) report(t *testing.T, seconds int64, paused bool) {
	t.Helper()
	body := `{"PlaySessionId":"play-1","MediaSourceId":"` + f.source.ID +
		`","PositionTicks":` + strconv.FormatInt(seconds*10_000_000, 10) +
		`,"IsPaused":` + strconv.FormatBool(paused) + `}`
	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, f.session))
	rec := httptest.NewRecorder()
	f.handler.HandleSessionPlaying(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func (f *resumeScrobbleFixture) assertCalls(t *testing.T, want ...compatScrobbleCall) {
	t.Helper()
	assertCompatScrobbles(t, f.scrobbler.calls, want...)
}

func assertCompatScrobbles(t *testing.T, got []compatScrobbleCall, want ...compatScrobbleCall) {
	t.Helper()
	match := len(got) == len(want)
	for i := 0; match && i < len(got); i++ {
		match = got[i].action == want[i].action && got[i].event.PositionSeconds == want[i].event.PositionSeconds
	}
	if !match {
		gotSummary := make([]string, 0, len(got))
		for _, call := range got {
			gotSummary = append(gotSummary, fmt.Sprintf("%s@%v", call.action, call.event.PositionSeconds))
		}
		wantSummary := make([]string, 0, len(want))
		for _, call := range want {
			wantSummary = append(wantSummary, fmt.Sprintf("%s@%v", call.action, call.event.PositionSeconds))
		}
		t.Fatalf("scrobbles = %v, want %v", gotSummary, wantSummary)
	}
}

func scrobbleAt(action string, seconds float64) compatScrobbleCall {
	return compatScrobbleCall{action: action, event: watchsync.ScrobbleEvent{PositionSeconds: seconds}}
}

// A client that resumes through PositionTicks on its first Playing report,
// without StartTimeTicks on PlaybackInfo, must still get the resume point to
// the provider (#1712). Later reports do not repeat the start.
func TestHandlePlaybackReportResendsStartWithResumePosition(t *testing.T) {
	f := newResumeScrobbleFixture(0)
	f.startStream(t)
	f.report(t, 551, false)
	f.report(t, 561, false)

	f.assertCalls(t, scrobbleAt("start", 0), scrobbleAt("start", 551))
	if event := f.scrobbler.calls[1].event; event.PlaybackSessionID != "upstream-started" ||
		event.MediaItemID != "movie-1" || event.DurationSeconds != 3600 {
		t.Fatalf("resent start = %+v", event)
	}
}

func TestCompatTeardownScrobblesAuthoritativeStopExactlyOnce(t *testing.T) {
	tests := []struct {
		name          string
		stoppedFirst  bool
		wantPositions []float64
	}{
		{name: "stopped report first", stoppedFirst: true, wantPositions: []float64{90}},
		{name: "active encodings first", stoppedFirst: false, wantPositions: []float64{90}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &testCompatSessionManager{sessions: map[string]*playback.Session{
				"upstream-1": {
					ID:          "upstream-1",
					UserID:      7,
					ProfileID:   "profile-1",
					MediaFileID: 42,
					Position:    45,
				},
			}}
			h, store := newActiveEncodingsHandler(mgr)
			scrobbler := &recordingCompatWatchScrobbler{}
			h.WatchScrobbler = scrobbler
			source := PlaybackMediaSource{ID: "source-1", FileID: 42, Version: testCompatVersion()}
			store.Put(PlaybackSession{
				ID:                       "play-1",
				CompatToken:              "token-1",
				ItemID:                   "movie-1",
				UpstreamSessionID:        "upstream-1",
				UpstreamPlayMethod:       "direct",
				ProgressPersistenceKnown: true,
				MediaSources:             []PlaybackMediaSource{source},
			})

			stopped := func() {
				req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped",
					strings.NewReader(`{"PlaySessionId":"play-1","MediaSourceId":"source-1","PositionTicks":900000000}`))
				req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
					&Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"}))
				rec := httptest.NewRecorder()
				h.HandleSessionPlayingStopped(rec, req)
				if rec.Code != http.StatusNoContent {
					t.Fatalf("stopped status = %d", rec.Code)
				}
			}
			activeEncodings := func() {
				req := withCompatSession(httptest.NewRequest(http.MethodDelete,
					"/Videos/ActiveEncodings?PlaySessionId=play-1", nil), "token-1")
				rec := httptest.NewRecorder()
				h.HandleDeleteActiveEncodings(rec, req)
				if rec.Code != http.StatusNoContent {
					t.Fatalf("active encodings status = %d", rec.Code)
				}
			}

			if tt.stoppedFirst {
				stopped()
				activeEncodings()
			} else {
				activeEncodings()
				stopped()
			}

			if len(scrobbler.calls) != len(tt.wantPositions) {
				t.Fatalf("scrobble calls = %+v, want positions %v", scrobbler.calls, tt.wantPositions)
			}
			for i, wantPosition := range tt.wantPositions {
				if scrobbler.calls[i].action != "stop" || scrobbler.calls[i].event.PositionSeconds != wantPosition {
					t.Fatalf("stop call %d = %+v, want position %v", i, scrobbler.calls[i], wantPosition)
				}
			}
		})
	}
}

func TestActiveEncodingsFallbackAllowsLaterAuthoritativeStop(t *testing.T) {
	mgr := &testCompatSessionManager{sessions: map[string]*playback.Session{
		"upstream-1": {
			ID:          "upstream-1",
			UserID:      7,
			ProfileID:   "profile-1",
			MediaFileID: 42,
			Position:    45,
		},
	}}
	h, store := newActiveEncodingsHandler(mgr)
	releases := make(chan struct{}, 2)
	h.playbackStore = &terminalReleaseObservingStore{
		CompatPlaybackStore: store,
		releases:            releases,
	}
	scrobbler := &channelCompatWatchScrobbler{stopEvents: make(chan watchsync.ScrobbleEvent, 2)}
	h.WatchScrobbler = scrobbler
	h.terminalFallbackDelay = 10 * time.Millisecond
	store.Put(PlaybackSession{
		ID:                       "play-1",
		CompatToken:              "token-1",
		ItemID:                   "movie-1",
		UpstreamSessionID:        "upstream-1",
		ProgressPersistenceKnown: true,
		MediaSources: []PlaybackMediaSource{{
			ID: "source-1", FileID: 42, Version: testCompatVersion(),
		}},
	})

	req := withCompatSession(httptest.NewRequest(http.MethodDelete,
		"/Videos/ActiveEncodings?PlaySessionId=play-1", nil), "token-1")
	rec := httptest.NewRecorder()
	h.HandleDeleteActiveEncodings(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}

	select {
	case event := <-scrobbler.stopEvents:
		if event.PositionSeconds != 45 || event.PlaybackSessionID != "upstream-1" {
			t.Fatalf("fallback stop = %+v, want upstream-1 at 45s", event)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ActiveEncodings terminal fallback")
	}
	select {
	case <-releases:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for fallback delivery lease release")
	}
	terminal, ok := store.GetFinalizable("play-1", "token-1")
	if !ok || !terminal.TerminalFallbackSent || terminal.TerminalAuthoritative {
		t.Fatalf("fallback terminal state = ok=%v session=%+v", ok, terminal)
	}

	stoppedReq := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(
		`{"PlaySessionId":"play-1","MediaSourceId":"source-1","PositionTicks":900000000}`))
	stoppedReq = stoppedReq.WithContext(context.WithValue(stoppedReq.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"}))
	stoppedRec := httptest.NewRecorder()
	h.HandleSessionPlayingStopped(stoppedRec, stoppedReq)
	if stoppedRec.Code != http.StatusNoContent {
		t.Fatalf("stopped status = %d", stoppedRec.Code)
	}
	select {
	case event := <-scrobbler.stopEvents:
		if event.PositionSeconds != 90 {
			t.Fatalf("authoritative stop = %+v, want 90s", event)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for authoritative stop after fallback")
	}
	if _, ok := store.GetFinalizable("play-1", "token-1"); ok {
		t.Fatal("authoritative terminal event remained after delivery")
	}
}

func TestStoppedScrobbleQueueFailureRetainsAndRetriesTerminalEvent(t *testing.T) {
	handler, mgr, _, sourceID := newReportLivenessHandler("upstream-1", true)
	scrobbler := &channelCompatWatchScrobbler{
		stopEvents: make(chan watchsync.ScrobbleEvent, 1),
		failStops:  1,
	}
	handler.WatchScrobbler = scrobbler
	mgr.sessions["upstream-1"].UserID = 7
	mgr.sessions["upstream-1"].ProfileID = "profile-1"
	mgr.sessions["upstream-1"].MediaFileID = 42

	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(
		`{"PlaySessionId":"play-1","MediaSourceId":"`+sourceID+`","PositionTicks":900000000}`))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
		&Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"}))
	rec := httptest.NewRecorder()
	handler.HandleSessionPlayingStopped(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if _, ok := handler.playbackStore.GetFinalizable("play-1", "token-1"); !ok {
		t.Fatal("terminal event was deleted after queue failure")
	}

	select {
	case event := <-scrobbler.stopEvents:
		if event.PositionSeconds != 90 {
			t.Fatalf("retried stop = %+v, want 90s", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for terminal queue retry")
	}
	awaitTerminalCompleted(t, handler.playbackStore, "play-1", "token-1",
		"authoritative terminal event remained after successful retry")
}

// deadlineCompatWatchScrobbler acts like a watch-provider plugin that keeps a
// reserve before the host deadline: it defers, without writing, a stop whose
// remaining time is under needs.
type deadlineCompatWatchScrobbler struct {
	confirmingCompatWatchScrobbler
	store      *PlaybackSessionStore
	needs      time.Duration
	deadline   time.Time
	claimUntil time.Time
}

func (s *deadlineCompatWatchScrobbler) ScrobbleStopConfirmed(ctx context.Context, _ watchsync.ScrobbleEvent) error {
	s.confirmedCalls++
	s.deadline, _ = ctx.Deadline()
	if pending, ok := s.store.GetFinalizable("play-1", "token-1"); ok {
		s.claimUntil = pending.TerminalClaimUntil
	}
	if s.confirmedErr != nil {
		return s.confirmedErr
	}
	if time.Until(s.deadline) < s.needs {
		return errors.New("provider sync time limit reached; the event will be retried")
	}
	return nil
}

// Based on the reproduction in issue #3506 and the reporter's test on their
// fork.
func TestConfirmedTerminalStopDelivery(t *testing.T) {
	providerDown := errors.New("provider unavailable")
	tests := []struct {
		name        string
		needs       time.Duration
		err         error
		stoppedAgo  time.Duration
		wantPending bool
	}{
		// A plugin keeps a 5-second reserve, and a cold provider write can take
		// 15 seconds more.
		{name: "provider keeping a reserve has time to write", needs: 20 * time.Second},
		{name: "recent failing stop is kept for retry", err: providerDown, stoppedAgo: time.Minute, wantPending: true},
		{name: "stop failing past its retry window is dropped", err: providerDown, stoppedAgo: compatConfirmedStopRetryWindow + time.Minute},
		{
			name:        "stop still being confirmed past its retry window is kept",
			err:         errors.Join(providerDown, fmt.Errorf("mdblist: %w", watchsync.ErrConfirmedStopInProgress)),
			stoppedAgo:  compatConfirmedStopRetryWindow + time.Minute,
			wantPending: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{ID: "play-1", CompatToken: "token-1"})
			event := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1", OccurredAt: time.Now().Add(-tt.stoppedAgo)}
			if _, err := store.StageTerminal("play-1", "token-1", event, true); err != nil {
				t.Fatalf("stage terminal event: %v", err)
			}
			scrobbler := &deadlineCompatWatchScrobbler{store: store, needs: tt.needs}
			scrobbler.confirmedErr = tt.err
			handler := &PlaybackHandler{playbackStore: store, WatchScrobbler: scrobbler}

			handler.deliverCompatTerminal(context.Background(), "play-1", "token-1", true, time.Time{}, 0, false)

			if scrobbler.deadline.IsZero() {
				t.Fatal("confirmed stop dispatched without a deadline")
			}
			if !scrobbler.claimUntil.After(scrobbler.deadline) {
				t.Fatalf("terminal claim lease ends at %s, before the dispatch deadline %s",
					scrobbler.claimUntil.Format(time.RFC3339Nano), scrobbler.deadline.Format(time.RFC3339Nano))
			}
			if _, pending := store.GetFinalizable("play-1", "token-1"); pending != tt.wantPending {
				t.Fatalf("stop pending = %v, want %v (%s left before the deadline)",
					pending, tt.wantPending, time.Until(scrobbler.deadline).Round(time.Second))
			}

			// Only a stop still pending is delivered again by the recovery scan.
			if err := recoverPendingTerminalScrobbles(context.Background(), handler); err != nil {
				t.Fatalf("recover terminal events: %v", err)
			}
			wantCalls := 1
			if tt.wantPending {
				wantCalls = 2
			}
			if scrobbler.confirmedCalls != wantCalls {
				t.Fatalf("confirmed stop calls = %d, want %d", scrobbler.confirmedCalls, wantCalls)
			}
		})
	}
}

func TestTerminalScrobbleRecoveryRotatesPastPoisonBatch(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	for i := 0; i <= compatTerminalRecoveryBatchSize; i++ {
		id := fmt.Sprintf("play-%03d", i)
		store.Put(PlaybackSession{ID: id, CompatToken: "token-1"})
		if _, err := store.StageTerminal(
			id,
			"token-1",
			watchsync.ScrobbleEvent{PlaybackSessionID: fmt.Sprintf("upstream-%03d", i)},
			true,
		); err != nil {
			t.Fatalf("stage terminal event %s: %v", id, err)
		}
	}
	scrobbler := &poisonBatchCompatWatchScrobbler{deliverableSessionID: "upstream-100"}
	handler := &PlaybackHandler{playbackStore: store, WatchScrobbler: scrobbler}

	if err := recoverPendingTerminalScrobbles(context.Background(), handler); err != nil {
		t.Fatalf("recover poison batch: %v", err)
	}
	if _, ok := store.GetFinalizable("play-100", "token-1"); !ok {
		t.Fatal("first bounded scan unexpectedly reached the event after the poison batch")
	}
	if err := recoverPendingTerminalScrobbles(context.Background(), handler); err != nil {
		t.Fatalf("recover after poison batch: %v", err)
	}
	if _, ok := store.GetFinalizable("play-100", "token-1"); ok {
		t.Fatal("event after poison batch remained starved on the next scan")
	}
	if calls := scrobbler.stopCalls.Load(); calls != compatTerminalRecoveryBatchSize+1 {
		t.Fatalf("recovery attempts = %d, want %d", calls, compatTerminalRecoveryBatchSize+1)
	}
}

func TestReapedSessionFallbackHonorsProgressPersistencePolicy(t *testing.T) {
	tests := []struct {
		name     string
		known    bool
		disabled bool
	}{
		{name: "disabled", known: true, disabled: true},
		{name: "legacy row with unknown policy", known: false, disabled: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _, _, sourceID := newReportLivenessHandler("upstream-reaped", false)
			scrobbler := &recordingCompatWatchScrobbler{}
			handler.WatchScrobbler = scrobbler
			if err := handler.playbackStore.Update("play-1", func(session *PlaybackSession) error {
				session.ProgressPersistenceKnown = tt.known
				session.DisableProgressPersistence = tt.disabled
				return nil
			}); err != nil {
				t.Fatalf("set progress policy: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(
				`{"PlaySessionId":"play-1","MediaSourceId":"`+sourceID+`","PositionTicks":900000000}`))
			req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
				&Session{Token: "token-1", StreamAppUserID: 7, ProfileID: "profile-1"}))
			rec := httptest.NewRecorder()
			handler.HandleSessionPlayingStopped(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if len(scrobbler.calls) != 0 {
				t.Fatalf("privacy-suppressed fallback emitted scrobble: %+v", scrobbler.calls)
			}
		})
	}
}

// awaitTerminalCompleted waits for the delivery path to retire a terminal event.
//
// The mirror of awaitTerminalFallbackSent, and racy for the same reason:
// CompleteTerminal runs after the dispatch that puts the event on the scrobbler
// channel, so a test that reads the store the instant it receives can see the
// entry still present. Waiting for its absence removes the ordering dependence.
func awaitTerminalCompleted(t *testing.T, store terminalFinalizableStore, id, token, message string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := store.GetFinalizable(id, token); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		runtime.Gosched()
	}
}

// terminalFinalizableStore is the one method these waits need, so they work on
// the concrete store and on the handler's interface field alike.
type terminalFinalizableStore interface {
	GetFinalizable(id, compatToken string) (*PlaybackSession, bool)
}
