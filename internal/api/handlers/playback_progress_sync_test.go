package handlers

import (
	"context"
	"sync"
	"sync/atomic"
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

type countingThresholdSettings struct {
	mu       sync.Mutex
	values   map[string]string
	getCalls atomic.Int32
	manyCall atomic.Int32
}

func (c *countingThresholdSettings) Get(_ context.Context, key string) (string, error) {
	c.getCalls.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values[key], nil
}

func (c *countingThresholdSettings) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	c.manyCall.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := c.values[key]; ok {
			out[key] = value
		}
	}
	return out, nil
}

func (c *countingThresholdSettings) set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = value
}

func (c *countingThresholdSettings) totalCalls() int32 {
	return c.getCalls.Load() + c.manyCall.Load()
}

// Progress heartbeats read watch thresholds from the shared AdminDefaults
// snapshot instead of querying server_settings on every report, pick up admin
// updates after Changed, and keep falling back to SettingsRepo when
// AdminDefaults is nil.
func TestApplyProgressV2UsesAdminDefaultsThresholdsCache(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	store := newPlaybackTestStore(t)
	f.handler.StoreProvider = testUserStoreProvider{store: store}
	f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-threshold", Duration: 1000}}

	cachedBacking := &countingThresholdSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey:   "75",
		userstore.MinResumeThresholdSettingKey: "15",
	}}
	fallbackRepo := &countingThresholdSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey:   "95",
		userstore.MinResumeThresholdSettingKey: "5",
	}}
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

	if got := cachedBacking.manyCall.Load(); got != 1 {
		t.Fatalf("AdminDefaults backing GetMany calls across 3 heartbeats = %d, want 1", got)
	}
	if got := fallbackRepo.totalCalls(); got != 0 {
		t.Fatalf("SettingsRepo calls when AdminDefaults is wired = %d, want 0", got)
	}

	// Invalidation picks up an updated threshold without waiting for the TTL.
	cachedBacking.set(userstore.WatchedThresholdSettingKey, "88")
	f.handler.AdminDefaults.Changed(f.ctx, userstore.WatchedThresholdSettingKey)
	if got := f.handler.playbackThresholds(f.ctx); got.WatchedPct != 88 || cachedBacking.manyCall.Load() != 2 {
		t.Fatalf("after Changed: thresholds=%+v calls=%d, want watched=88 calls=2", got, cachedBacking.manyCall.Load())
	}

	// Without AdminDefaults, playbackThresholds falls back to SettingsRepo.
	f.handler.AdminDefaults = nil
	if got := f.handler.playbackThresholds(f.ctx); got.WatchedPct != 95 || got.MinResumePct != 5 {
		t.Fatalf("fallback thresholds = %+v, want watched=95 minResume=5", got)
	}
	if got := fallbackRepo.totalCalls(); got != 1 {
		t.Fatalf("fallback SettingsRepo calls = %d, want 1", got)
	}
}

func TestProgressHandlerUsesAdminDefaultsThresholdsCache(t *testing.T) {
	store := newPlaybackTestStore(t)
	h := NewProgressHandler(testUserStoreProvider{store: store})

	cachedBacking := &countingThresholdSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey: "75",
	}}
	fallbackRepo := &countingThresholdSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey: "95",
	}}
	h.AdminDefaults = config.NewAdminDefaults(cachedBacking)
	h.SettingsRepo = fallbackRepo

	for _, item := range []string{"movie-1", "movie-2"} {
		out, err := h.SyncProgress(t.Context(), 1, "profile-1", []ProgressSyncUpdate{
			{MediaItemID: item, Position: 80, Duration: 100},
		})
		if err != nil || len(out) != 1 || out[0].Status != "ok" {
			t.Fatalf("SyncProgress(%s) = %+v, %v", item, out, err)
		}
		got, err := store.GetProgress(t.Context(), "profile-1", item)
		if err != nil || got == nil || !got.Completed {
			t.Fatalf("stored progress(%s) = %+v, %v; want completed=true under cached 75%% threshold", item, got, err)
		}
	}
	if got := cachedBacking.manyCall.Load(); got != 1 {
		t.Fatalf("AdminDefaults backing GetMany calls across 2 syncs = %d, want 1", got)
	}
	if got := fallbackRepo.totalCalls(); got != 0 {
		t.Fatalf("SettingsRepo calls when AdminDefaults is wired = %d, want 0", got)
	}

	h.AdminDefaults = nil
	out, err := h.SyncProgress(t.Context(), 1, "profile-1", []ProgressSyncUpdate{
		{MediaItemID: "movie-3", Position: 80, Duration: 100},
	})
	if err != nil || len(out) != 1 || out[0].Status != "ok" {
		t.Fatalf("fallback SyncProgress = %+v, %v", out, err)
	}
	got, err := store.GetProgress(t.Context(), "profile-1", "movie-3")
	if err != nil || got == nil || got.Completed {
		t.Fatalf("fallback progress = %+v, %v; want completed=false under 95%% SettingsRepo threshold", got, err)
	}
	if got := fallbackRepo.totalCalls(); got != 1 {
		t.Fatalf("fallback SettingsRepo calls = %d, want 1", got)
	}
}
