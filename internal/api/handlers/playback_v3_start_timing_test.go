package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// startDelaysV3 is how long each read of a start takes.
type startDelaysV3 struct {
	attempt, file, settings, audio, preflight, resume time.Duration
}

func delayStartReadV3(d time.Duration) {
	time.Sleep(d) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
}

type slowAttemptStoreV3 struct {
	playback.PlanStoreV3
	delay time.Duration
}

func (s slowAttemptStoreV3) GetAttemptByPlaybackAttemptID(ctx context.Context, id string) (*playback.AttemptRecordV3, error) {
	delayStartReadV3(s.delay)
	return s.PlanStoreV3.GetAttemptByPlaybackAttemptID(ctx, id)
}

type slowFileResolverV3 struct {
	testPlaybackFileResolver
	delay time.Duration
}

func (r slowFileResolverV3) GetByID(ctx context.Context, id int) (*models.MediaFile, error) {
	delayStartReadV3(r.delay)
	return r.testPlaybackFileResolver.GetByID(ctx, id)
}

type slowSettingsRepoV3 struct {
	*mutablePlaybackSettingsV3
	delay time.Duration
}

func (s slowSettingsRepoV3) GetMany(ctx context.Context, keys ...string) (map[string]string, error) {
	delayStartReadV3(s.delay)
	return s.mutablePlaybackSettingsV3.GetMany(ctx, keys...)
}

type slowUserStoreV3 struct {
	userstore.UserStore
	audio, resume time.Duration
}

func (s slowUserStoreV3) GetAudioPreference(ctx context.Context, profileID, seriesID string) (*userstore.AudioPreference, error) {
	delayStartReadV3(s.audio)
	return s.UserStore.GetAudioPreference(ctx, profileID, seriesID)
}

func (s slowUserStoreV3) GetProgress(ctx context.Context, profileID, mediaItemID string) (*userstore.WatchProgress, error) {
	delayStartReadV3(s.resume)
	return s.UserStore.GetProgress(ctx, profileID, mediaItemID)
}

// slowMissingMarkerV3 makes the file check of a missing file slow, as a
// sleeping disk makes its stat.
type slowMissingMarkerV3 struct{ delay time.Duration }

func (m slowMissingMarkerV3) MarkMissing(context.Context, int, string, time.Time) error {
	delayStartReadV3(m.delay)
	return nil
}

// The start timing log is how a slow start is diagnosed, so each read that runs
// alongside others has to report its own time, not its neighbors' (#6563).
func TestStartTimingLogAttributesParallelReads(t *testing.T) {
	const slow, slower = 2 * time.Second, 3 * time.Second
	for _, tc := range []struct {
		name   string
		delays startDelaysV3
		want   map[string]int64
	}{
		{
			name:   "file check",
			delays: startDelaysV3{preflight: slow},
			want:   map[string]int64{"total_ms": 2000, "file_preflight_ms": 2000},
		},
		{
			name:   "audio preference and resume overlap",
			delays: startDelaysV3{audio: slow, resume: slower},
			want:   map[string]int64{"total_ms": 3000, "audio_preference_ms": 2000, "resume_ms": 3000},
		},
		{
			name:   "attempt lookup, file load and settings overlap",
			delays: startDelaysV3{attempt: time.Second, file: slow, settings: slower},
			want:   map[string]int64{"total_ms": 3000, "idempotency_ms": 1000, "file_load_probe_ms": 2000, "planner_settings_ms": 3000},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			file := v3HandlerFixtureFile(t)
			wantStatus := http.StatusCreated
			if tc.delays.preflight > 0 {
				file.FilePath = filepath.Join(t.TempDir(), "missing.mp4")
				wantStatus = http.StatusNotFound
			}
			store := newPlaybackTestStore(t)
			body := marshalV3StartRequest(t, v3HandlerStartRequest())

			synctest.Test(t, func(t *testing.T) {
				handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), slowFileResolverV3{testPlaybackFileResolver{file: file}, tc.delays.file})
				handler.PlanStoreV3 = slowAttemptStoreV3{handler.PlanStoreV3, tc.delays.attempt}
				handler.SettingsRepo = slowSettingsRepoV3{&mutablePlaybackSettingsV3{values: map[string]string{}}, tc.delays.settings}
				handler.StoreProvider = testUserStoreProvider{store: slowUserStoreV3{store, tc.delays.audio, tc.delays.resume}}
				handler.ItemAccess = allowAllPlaybackItemAccess{}
				handler.MissingMarker = slowMissingMarkerV3{tc.delays.preflight}
				// A started session's background workers have to exit with the bubble.
				defer func() {
					synctest.Wait()
					if handler.v3StartEffectsQueue != nil {
						close(handler.v3StartEffectsQueue)
					}
					if handler.v3EventQueue != nil {
						close(handler.v3EventQueue)
					}
				}()

				rr := httptest.NewRecorder()
				serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start", strings.NewReader(body)).WithContext(newAuthorizedPlaybackContext()))
				if rr.Code != wantStatus {
					t.Fatalf("status = %d, want %d, body = %s", rr.Code, wantStatus, rr.Body.String())
				}
			})

			var entry map[string]any
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, `"protocol v3 start timing"`) {
					t.Log(line)
					if err := json.Unmarshal([]byte(line), &entry); err != nil {
						t.Fatal(err)
					}
				}
			}
			if entry == nil {
				t.Fatalf("no start timing in log:\n%s", logs.String())
			}
			for key, value := range entry {
				if got, ok := value.(float64); ok && int64(got) != tc.want[key] {
					t.Errorf("%s = %v, want %d", key, got, tc.want[key])
				}
			}
			for key := range tc.want {
				if _, ok := entry[key]; !ok {
					t.Errorf("%s is missing from the log", key)
				}
			}
		})
	}
}
