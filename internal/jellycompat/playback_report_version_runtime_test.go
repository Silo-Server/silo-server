package jellycompat

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func versionedReportVersions() (theatrical, extended catalog.FileVersion) {
	theatrical = testCompatVersion()
	extended = testCompatVersion()
	extended.FileID, extended.Duration = 43, 5400
	return theatrical, extended
}

// newVersionedReportHandler lists the given versions on play-1 and records
// upstreamFileID as the file its upstream session streams.
func newVersionedReportHandler(t *testing.T, registerUpstream bool, listed []catalog.FileVersion, upstreamFileID int) (*PlaybackHandler, *testCompatSessionManager, userstore.UserStore) {
	t.Helper()
	handler, mgr, _, _ := newReportLivenessHandler("upstream-1", registerUpstream)
	store := newJellycompatUserStore(t)
	handler.storeProvider = compatTestUserStoreProvider{store: store}
	sources := make([]PlaybackMediaSource, 0, len(listed))
	for _, version := range listed {
		sources = append(sources, testCompatSource(handler.codec, version))
	}
	if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
		play.MediaSources = sources
		play.UpstreamMediaFileID = upstreamFileID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return handler, mgr, store
}

func TestReportedSourceFallbacks(t *testing.T) {
	codec := NewResourceIDCodec()
	theatrical, extended := versionedReportVersions()
	unknownRuntime := extended
	unknownRuntime.Duration = 0
	sources := func(versions ...catalog.FileVersion) []PlaybackMediaSource {
		out := make([]PlaybackMediaSource, 0, len(versions))
		for _, version := range versions {
			out = append(out, testCompatSource(codec, version))
		}
		return out
	}
	for _, tc := range []struct {
		name          string
		play          PlaybackSession
		mediaSourceID string
		want          float64
	}{
		{"unknown MediaSourceId uses the upstream file", PlaybackSession{MediaSources: sources(theatrical, extended), UpstreamMediaFileID: 43}, "not-a-source", 5400},
		{"nothing identifies the version", PlaybackSession{MediaSources: sources(theatrical, extended)}, "", 3600},
		{"played version without a runtime", PlaybackSession{MediaSources: sources(theatrical, unknownRuntime), UpstreamMediaFileID: 43}, "", 0},
	} {
		got := 0.0
		if source, _ := reportedSource(&tc.play, tc.mediaSourceID); source != nil {
			got = float64(source.Version.Duration)
		}
		if got != tc.want {
			t.Errorf("%s: duration = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A progress report inside the played version's end credits finishes the
// title below the % threshold. Another cut's credits don't count, nor do the
// credits of a version the play doesn't identify: the first listed one is
// only a guess at what plays. The credits are the ones PlaybackInfo stored on
// each source.
func TestProgressReportFinishesAtPlayedVersionCredits(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		theatricalEnd, extendedEnd float64
		upstreamFileID             int
		position                   int64
		wantCompleted              bool
	}{
		// 4600 s is past the extended cut's credits but only 85% of it.
		{name: "played cut's credits", extendedEnd: 4550, upstreamFileID: 43, position: 4600, wantCompleted: true},
		{name: "other cut's credits", theatricalEnd: 3000, upstreamFileID: 43, position: 4600},
		// 3100 s is past the theatrical cut's credits but only 86% of it.
		{name: "unidentified version's credits", theatricalEnd: 3000, position: 3100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			theatrical, extended := versionedReportVersions()
			handler, _, store := newVersionedReportHandler(t, true, []catalog.FileVersion{theatrical, extended}, tc.upstreamFileID)
			if err := handler.playbackStore.Update("play-1", func(play *PlaybackSession) error {
				play.MediaSources[0].EndCreditsStart = tc.theatricalEnd
				play.MediaSources[1].EndCreditsStart = tc.extendedEnd
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			body := fmt.Sprintf(`{"PlaySessionId":"play-1","PositionTicks":%d}`, tc.position*10_000_000)
			req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Progress", strings.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), compatSessionKey,
				&Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
			rec := httptest.NewRecorder()
			handler.HandleSessionPlayingProgress(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			progress, err := store.GetProgress(context.Background(), "profile-1", "movie-1")
			if err != nil {
				t.Fatal(err)
			}
			if progress == nil || progress.Completed != tc.wantCompleted {
				t.Fatalf("progress = %+v, want completed %v", progress, tc.wantCompleted)
			}
		})
	}
}

type countingCompatSettings struct {
	mu        sync.Mutex
	values    map[string]string
	getCalls  atomic.Int32
	manyCalls atomic.Int32
}

func (c *countingCompatSettings) Get(_ context.Context, key string) (string, error) {
	c.getCalls.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.values[key], nil
}

func (c *countingCompatSettings) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	c.manyCalls.Add(1)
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

func (c *countingCompatSettings) set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = value
}

func (c *countingCompatSettings) totalCalls() int32 {
	return c.getCalls.Load() + c.manyCalls.Load()
}

// Jellyfin progress heartbeats read watch thresholds from AdminDefaults once
// instead of hitting SettingsRepo on every report, observe Changed reloads,
// and fall back to SettingsRepo when AdminDefaults is nil.
func TestJellyfinProgressReportUsesAdminDefaultsCache(t *testing.T) {
	theatrical, _ := versionedReportVersions() // 3600s duration
	handler, _, store := newVersionedReportHandler(t, true, []catalog.FileVersion{theatrical}, theatrical.FileID)

	cachedBacking := &countingCompatSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey: "75",
		userstore.MinResumeUnitSettingKey:    userstore.MinResumeUnitMinutes,
		userstore.MinResumeMinutesSettingKey: "2",
	}}
	fallbackRepo := &countingCompatSettings{values: map[string]string{
		userstore.WatchedThresholdSettingKey:   "95",
		userstore.MinResumeThresholdSettingKey: "5",
	}}
	handler.AdminDefaults = config.NewAdminDefaults(cachedBacking)
	handler.SettingsRepo = fallbackRepo

	report := func(posSeconds int64) {
		t.Helper()
		body := fmt.Sprintf(`{"PlaySessionId":"play-1","PositionTicks":%d}`, posSeconds*10_000_000)
		rec := postProgressReport(handler, body)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
	}

	// Below the 2-minute cached min-resume floor -> skipped.
	report(90)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got != nil {
		t.Fatalf("progress under 2m cached floor = %+v, %v; want nil", got, err)
	}

	// Past 2 minutes, below 75% -> saved in progress.
	report(1800)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.PositionSeconds != 1800 || got.Completed {
		t.Fatalf("mid-play progress = %+v, %v; want position=1800 completed=false", got, err)
	}

	// Past 75% (2700s of 3600s) -> marked completed.
	report(2800)
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || !got.Completed {
		t.Fatalf("finished progress = %+v, %v; want completed=true", got, err)
	}

	if got := cachedBacking.manyCalls.Load(); got != 1 {
		t.Fatalf("AdminDefaults backing GetMany calls across 3 heartbeats = %d, want 1", got)
	}
	if got := fallbackRepo.totalCalls(); got != 0 {
		t.Fatalf("SettingsRepo calls when AdminDefaults is wired = %d, want 0", got)
	}

	// Invalidation reloads the cached thresholds immediately.
	cachedBacking.set(userstore.WatchedThresholdSettingKey, "82")
	handler.AdminDefaults.Changed(t.Context(), userstore.WatchedThresholdSettingKey)
	if got := handler.playbackThresholds(t.Context()); got.WatchedPct != 82 || cachedBacking.manyCalls.Load() != 2 {
		t.Fatalf("after Changed: thresholds=%+v calls=%d, want watched=82 calls=2", got, cachedBacking.manyCalls.Load())
	}

	// Without AdminDefaults, playbackThresholds falls back to SettingsRepo.
	handler.AdminDefaults = nil
	if got := handler.playbackThresholds(t.Context()); got.WatchedPct != 95 || got.MinResumePct != 5 {
		t.Fatalf("fallback thresholds = %+v, want watched=95 minResume=5", got)
	}
	if got := fallbackRepo.totalCalls(); got != 1 {
		t.Fatalf("fallback SettingsRepo calls = %d, want 1", got)
	}
}
