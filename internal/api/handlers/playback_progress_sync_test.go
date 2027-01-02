package handlers

import (
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// positionOnlySamples is how many heartbeats each test sends without a pause
// change.
const positionOnlySamples = 2

// A progress heartbeat must not reconcile the node's whole session snapshot.
// The periodic reconcile tick carries position; a pause flip and a stop still
// sync at once.
func TestApplyProgressV2SyncsSessionsOnlyOnPauseFlip(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	syncer := &recordingSessionSyncer{}
	f.handler.SessionSyncer = syncer

	sequence := int64(0)
	send := func(position float64, paused bool) {
		t.Helper()
		sequence++
		command := PlaybackProgressCommand{Sequence: sequence, Position: position, IsPaused: paused}
		if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, command); err != nil {
			t.Fatalf("progress %d: %v", sequence, err)
		}
	}

	for i := 1; i <= positionOnlySamples; i++ {
		send(float64(i*10), false)
	}
	t.Logf("v2: %d position-only samples -> %d syncs", positionOnlySamples, syncer.calls)
	if syncer.calls != 0 {
		t.Fatalf("position-only samples synced %d times, want 0", syncer.calls)
	}

	assertProgressSyncs(t, syncer, 1, func() { send(1010, true) })
	assertProgressSyncs(t, syncer, 1, func() { send(1010, true) })
	assertProgressSyncs(t, syncer, 2, func() { send(1020, false) })
	assertProgressSyncs(t, syncer, 3, func() {
		if _, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, PlaybackStopCommand{StopID: uuid.NewString()}); err != nil {
			t.Fatalf("stop: %v", err)
		}
	})
}

func assertProgressSyncs(t *testing.T, syncer *recordingSessionSyncer, want int, act func()) {
	t.Helper()
	act()
	if syncer.calls != want {
		t.Fatalf("syncs = %d, want %d", syncer.calls, want)
	}
}

// Progress heartbeats read watch thresholds from the shared AdminDefaults
// snapshot instead of querying server_settings on every report, and fall back
// to SettingsRepo when AdminDefaults is nil.
func TestApplyProgressV2UsesAdminDefaultsThresholdsCache(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	store := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-threshold", Duration: 1000}}

	cachedBacking := &mutablePlaybackSettingsV3{
		values: map[string]string{
			userstore.WatchedThresholdSettingKey:   "75",
			userstore.MinResumeThresholdSettingKey: "15",
		},
		getCalls: map[string]int{},
	}
	fallbackRepo := &mutablePlaybackSettingsV3{
		values: map[string]string{
			userstore.WatchedThresholdSettingKey:   "95",
			userstore.MinResumeThresholdSettingKey: "5",
		},
		getCalls: map[string]int{},
	}
	f.handler.AdminDefaults = config.NewAdminDefaults(cachedBacking)
	f.handler.SettingsRepo = fallbackRepo

	send := func(seq int64, pos float64) {
		t.Helper()
		if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: seq, Position: pos}); err != nil {
			t.Fatalf("progress %d: %v", seq, err)
		}
	}

	// Below the 15% cached min-resume floor -> discarded.
	send(1, 100)
	if got, err := store.GetProgress(f.ctx, f.caller.ProfileID, "movie-threshold"); err != nil || got != nil {
		t.Fatalf("progress below cached min-resume = %+v, %v; want nil", got, err)
	}

	// Between floor and 75% watched threshold -> saved in progress.
	send(2, 400)
	if got, err := store.GetProgress(f.ctx, f.caller.ProfileID, "movie-threshold"); err != nil || got == nil || got.PositionSeconds != 400 || got.Completed {
		t.Fatalf("mid-play progress = %+v, %v; want position=400 completed=false", got, err)
	}

	// Past the 75% cached watched threshold -> marked completed.
	send(3, 760)
	if got, err := store.GetProgress(f.ctx, f.caller.ProfileID, "movie-threshold"); err != nil || got == nil || !got.Completed {
		t.Fatalf("finished progress = %+v, %v; want completed=true", got, err)
	}

	if got := cachedBacking.getCalls[userstore.WatchedThresholdSettingKey]; got != 1 {
		t.Fatalf("AdminDefaults backing watched_threshold reads across 3 heartbeats = %d, want 1", got)
	}
	if len(fallbackRepo.getCalls) != 0 {
		t.Fatalf("SettingsRepo calls when AdminDefaults is wired = %v, want none", fallbackRepo.getCalls)
	}

	// Without AdminDefaults, playbackThresholds falls back to SettingsRepo.
	f.handler.AdminDefaults = nil
	if got := f.handler.playbackThresholds(f.ctx); got.WatchedPct != 95 || got.MinResumePct != 5 {
		t.Fatalf("fallback thresholds = %+v, want watched=95 minResume=5", got)
	}
	if got := fallbackRepo.getCalls[userstore.WatchedThresholdSettingKey]; got != 1 {
		t.Fatalf("fallback SettingsRepo watched_threshold reads = %d, want 1", got)
	}
}
