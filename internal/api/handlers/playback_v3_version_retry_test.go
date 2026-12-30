package handlers

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type routePlannerFuncV3 func(nodepool.RouteRequest) nodepool.Plan

func (routePlannerFuncV3) PlanSession(string, string, bool, int) nodepool.Plan {
	return nodepool.Plan{}
}

func (plan routePlannerFuncV3) PlanRoute(req nodepool.RouteRequest) nodepool.Plan { return plan(req) }

// A route can be refused before preparation looks at the session again. A stop
// that landed by then is still final, so the conversion must not start.
func TestStartPlaybackV2StopEndsStartWhoseRouteIsRefused(t *testing.T) {
	source, sibling := videoConversionVersionsV3(t)
	_, req := videoConversionStartV3(t, source)
	req.ClientFeatures = append(req.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3)
	handler := proxyGrantVersionHandlerV3(t, &recordingRecipeCardStoreV3{}, source, sibling)
	sessions, proxy, stopped := handler.sessionMgr.(*playback.SessionManager), directProxiesV3(1)[0], 0
	handler.NodePlanner = routePlannerFuncV3(func(route nodepool.RouteRequest) nodepool.Plan {
		if !route.NeedsProxy || route.NeedsTranscode {
			return nodepool.Plan{}
		}
		live := sessions.GetUserSessions(1)
		if len(live) == 0 {
			return nodepool.Plan{ProxyNode: proxy}
		}
		if live[0].MediaFileID != sibling.ID {
			t.Errorf("routing file %d, want %d", live[0].MediaFileID, sibling.ID)
		}
		if err := handler.stopPlaybackSessionByID(t.Context(), live[0].ID, ""); err != nil {
			t.Error(err)
		}
		stopped++
		return nodepool.Plan{}
	})
	started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, req)
	dropStartedSessionV3(t, handler, started)
	if stopped != 1 {
		t.Fatalf("stopped %d sessions, want 1", stopped)
	}
	if err != nil || started.PlaybackPlan != nil || started.Terminal == nil || started.Terminal.Reason != terminalSessionExpiredV3 {
		t.Fatalf("stopped start returned plan %+v, terminal %+v, error %v; want %s", started.PlaybackPlan, started.Terminal, err, terminalSessionExpiredV3)
	}
	if live := sessions.GetUserSessions(1); len(live) != 0 {
		t.Fatalf("%d sessions live after the stop", len(live))
	}
}

// A requested file within the budget can still need its video converted. When
// that conversion is refused too, a lower version that plays is tried.
func TestStartPlaybackV2TriesLowerVersionWhenRequestedFileFitsBudget(t *testing.T) {
	source, direct := videoConversionVersionsV3(t)
	source.Bitrate, source.VideoTracks[0].Bitrate, source.VideoTracks[0].Level = 7_000, 7_000, 51
	lower := lowerAlternateFileV3(direct)
	lower.ID, lower.Bitrate, lower.VideoTracks[0].Bitrate = 85, 5_000, 5_000
	lower.Resolution, lower.VideoTracks[0].Width, lower.VideoTracks[0].Height = "720p", 1280, 720
	lower.FilePath = writePlaybackTestMediaFile(t, "lower.mp4")
	_, req := videoConversionStartV3(t, source)
	req.ClientFeatures = append(req.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3, playback.FeatureAuthorizedMediaOriginsV3)
	req.BandwidthCapKbps = new(10_000)
	grants := &failingGrantStoreV3{paths: []string{direct.FilePath}}
	handler := proxyGrantVersionHandlerV3(t, grants, source, direct, lower)
	sessions := handler.sessionMgr.(*playback.SessionManager)
	sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
		return playback.SessionLimits{MaxStreams: 2, MaxTranscodes: 1}, nil
	})
	if _, err := sessions.StartSession(1, "profile-1", 999, playback.PlayTranscode, false); err != nil {
		t.Fatal(err)
	}
	started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, req)
	dropStartedSessionV3(t, handler, started)
	if grants.fails != 1 {
		t.Fatalf("%d grants failed, want one for file %d", grants.fails, direct.ID)
	}
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
	}
	if plan := started.PlaybackPlan; plan.EffectiveMediaFileID != lower.ID || plan.Delivery != playback.DeliveryOriginalHTTPV3 {
		t.Fatalf("played file %d by %s, want file %d by %s", plan.EffectiveMediaFileID, plan.Delivery, lower.ID, playback.DeliveryOriginalHTTPV3)
	}
}

// failProxyReadingV3 fails the first read of a connection other than the
// client's direct one, which is the proxy's.
type failProxyReadingV3 struct{ failed atomic.Bool }

func (f *failProxyReadingV3) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(data.SQL, "SELECT connection_key, probe_kbps") || slices.Contains(data.Args, any(versionDirectConnectionKeyV3)) ||
		!f.failed.CompareAndSwap(false, true) {
		return ctx
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (*failProxyReadingV3) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A failed read of the proxy's connection says nothing about the direct
// version, so the start reports it instead of converting the requested file.
func TestStartPlaybackV2ReportsFailedProxyReadingDB(t *testing.T) {
	source, sibling := videoConversionVersionsV3(t)
	_, req := videoConversionStartV3(t, source)
	handler := proxyGrantVersionHandlerV3(t, &recordingRecipeCardStoreV3{}, source, sibling)
	ctx, caller := prepareVersionProxyStartV3(t, handler, &req)
	poolConfig := connectionTestPool(t).Config()
	reading := &failProxyReadingV3{}
	poolConfig.ConnConfig.Tracer = reading
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	handler.Connections = &connectionstore.Store{Pool: pool}
	started, err := handler.StartPlaybackV2(ctx, caller, req)
	dropStartedSessionV3(t, handler, started)
	if !reading.failed.Load() {
		t.Fatal("the start never read the proxy's connection")
	}
	var refused *PlaybackOperationError
	if !errors.As(err, &refused) || refused.Status != http.StatusServiceUnavailable {
		t.Fatalf("got plan %+v, terminal %+v, error %v; want status %d", started.PlaybackPlan, started.Terminal, err, http.StatusServiceUnavailable)
	}
}

// Two mixes in one language are different picks. Only the server's own choice
// may move from one to the other.
func TestStartPlaybackV2KeepsThePickedMix(t *testing.T) {
	const theatrical, home = "Original theatrical mix", "New home video mix"
	for _, tc := range []struct {
		name            string
		source, sibling []string
		picked          int
		serverChoice    bool
		fileID          int
	}{
		{name: "same mix", source: []string{theatrical}, sibling: []string{theatrical}, fileID: 84},
		{name: "same mix among others", source: []string{home, theatrical}, sibling: []string{theatrical, home}, picked: 1, fileID: 84},
		{name: "another mix", source: []string{theatrical}, sibling: []string{home}, fileID: 42},
		{name: "another mix for the server's choice", source: []string{theatrical}, sibling: []string{home}, serverChoice: true, fileID: 84},
		{name: "only mix of each file, one untitled", source: []string{theatrical}, sibling: []string{""}, fileID: 84},
		{name: "one of two mixes, sibling untitled", source: []string{theatrical, home}, sibling: []string{""}, fileID: 42},
		{name: "codec names are no titles", source: []string{"ATSC A/52A (AC-3)"}, sibling: []string{"AAC (Advanced Audio Coding)"}, fileID: 84},
		{name: "one of two mixes with the same title", source: []string{"English", "English"}, sibling: []string{"English"}, picked: 1, fileID: 42},
		{name: "two mixes with the same title on the sibling", source: []string{"English"}, sibling: []string{"English", "English"}, fileID: 42},
		{name: "one of two commentaries with the same title", source: []string{"Commentary", "Commentary"}, sibling: []string{"Commentary"}, picked: 1, fileID: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, sibling := videoConversionVersionsV3(t)
			mixes := func(file *models.MediaFile, titles []string) {
				track := file.AudioTracks[0]
				file.AudioTracks = nil
				for _, title := range titles {
					track.Title = title
					file.AudioTracks = append(file.AudioTracks, track)
				}
			}
			mixes(source, tc.source)
			mixes(sibling, tc.sibling)
			_, req := videoConversionStartV3(t, source)
			if !tc.serverChoice {
				req.AudioTrackID = playback.TrackIDV3(source.ID, "audio", tc.picked)
			}
			handler := audioLimitsHandlerV3(playback.SessionLimits{}, source, source, sibling)
			handler.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpeg(t), t.TempDir())
			presetLocalRegistryV3(handler, videoConversionRegistryV3())
			started, err := handler.StartPlaybackV2(newAuthorizedPlaybackContext(), PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}, req)
			dropStartedSessionV3(t, handler, started)
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
			}
			if plan := started.PlaybackPlan; plan.EffectiveMediaFileID != tc.fileID {
				t.Fatalf("played file %d with %+v, want file %d", plan.EffectiveMediaFileID, plan.SelectedTracks.Audio, tc.fileID)
			}
		})
	}
}

// The bandwidth search of a retried start follows the direct version's rules
// on the start position and on the request's shared file-check deadline.
func TestLowerBufferedVersionChecksRetriedStart(t *testing.T) {
	sidecar := func(file *models.MediaFile) { fullDialogSidecarV3(t, file, true) }
	embedded := func(file *models.MediaFile) { embeddedTitlesV3(file, "Full Dialog") }
	for _, tc := range []struct {
		name string
		// subtitle adds the selected subtitle; nil leaves subtitles off.
		subtitle func(*models.MediaFile)
		position float64
		expired  bool
		fileID   int
	}{
		{name: "readable sidecar", subtitle: sidecar, position: 5, fileID: 84},
		{name: "file checks out of time", subtitle: sidecar, position: 5, expired: true, fileID: 42},
		{name: "embedded subtitle", subtitle: embedded, position: 5, fileID: 84},
		{name: "embedded subtitle and file checks out of time", subtitle: embedded, position: 5, expired: true, fileID: 42},
		{name: "subtitles off", position: 5, fileID: 84},
		{name: "subtitles off and file checks out of time", position: 5, expired: true, fileID: 42},
		{name: "start past the lower version's end", subtitle: sidecar, position: 598, fileID: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, lower := videoConversionVersionsV3(t)
			source.Duration, lower.Duration = 600, 597
			handler, req := videoConversionStartV3(t, source, lower)
			req.StartPosition = &tc.position
			if tc.subtitle != nil {
				tc.subtitle(source)
				tc.subtitle(lower)
				req.SubtitleTrackIndex = new(0)
			}
			req.AllowAlternateVersions, req.BandwidthCapKbps = new(false), new(9_500)
			ctx := withSourceReachV3(t.Context())
			conversion := planVideoConversionStartV3(t, ctx, handler, req, source)
			if tc.expired {
				sourceReachFromContext(ctx).deadline = time.Now().Add(-time.Second)
			}
			planning := videoConversionPlanningV3(source)
			planning.sameTracksAs = &conversion
			file, _, _ := handler.lowerBufferedVersion(httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), req, source, source, 0, &planning)
			if file.ID != tc.fileID {
				t.Fatalf("chose file %d, want %d", file.ID, tc.fileID)
			}
		})
	}
}

type probeEnsurerFuncV3 func(context.Context, *models.MediaFile) (*models.MediaFile, error)

func (repair probeEnsurerFuncV3) EnsureProbeOnly(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return repair(ctx, file)
}

func (repair probeEnsurerFuncV3) EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error) {
	return repair(ctx, file)
}

// The conversion is ready to be tried, so a retried start repairs a version's
// metadata only while its file checks have time left.
func TestLowerBufferedVersionEndsRepairWithFileChecks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		left    time.Duration
		hangs   bool
		repairs int
		fileID  int
	}{
		{name: "in time", left: time.Minute, repairs: 1, fileID: 84},
		{name: "deadline passed", left: -time.Second, fileID: 42},
		{name: "deadline passes during the repair", left: 50 * time.Millisecond, hangs: true, repairs: 1, fileID: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, lower := videoConversionVersionsV3(t)
			handler, req := videoConversionStartV3(t, source, lower)
			req.AllowAlternateVersions, req.BandwidthCapKbps = new(false), new(9_500)
			ctx := withSourceReachV3(t.Context())
			conversion := planVideoConversionStartV3(t, ctx, handler, req, source)
			stored := *lower
			lower.Duration = 0
			repairs := 0
			handler.ProbeEnsurer = probeEnsurerFuncV3(func(ctx context.Context, _ *models.MediaFile) (*models.MediaFile, error) {
				repairs++
				if !scanner.RepairStartLimited(ctx) {
					t.Error("a queued repair could start after the deadline")
				}
				if _, bounded := ctx.Deadline(); tc.hangs && bounded {
					<-ctx.Done()
				} else if tc.hangs {
					t.Error("the repair has no deadline")
				}
				return &stored, nil
			})
			sourceReachFromContext(ctx).deadline = time.Now().Add(tc.left)
			planning := videoConversionPlanningV3(source)
			planning.sameTracksAs = &conversion
			file, _, _ := handler.lowerBufferedVersion(httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx), req, source, source, 0, &planning)
			if file.ID != tc.fileID || repairs != tc.repairs {
				t.Fatalf("chose file %d after %d repairs, want file %d after %d", file.ID, repairs, tc.fileID, tc.repairs)
			}
		})
	}
}

// failingGrantStoreV3 refuses the grants of some files.
type failingGrantStoreV3 struct {
	recordingRecipeCardStoreV3
	paths []string
	fails int
}

func (s *failingGrantStoreV3) Put(ctx context.Context, id string, card playback.RecipeCard) error {
	if slices.Contains(s.paths, card.InputPath) {
		s.fails++
		return errors.New("grant store unavailable")
	}
	return s.recordingRecipeCardStoreV3.Put(ctx, id, card)
}

// Files 85 and 86 are lower originals within the proxy's budget; 85 is tried
// first. File 84 doesn't fit it, so the start goes on without a direct version.
// The conversion comes before a second attempt at another version, and another
// audio language comes last, for a track the server chose.
func TestStartPlaybackV2OrdersVersionsAfterFailuresDB(t *testing.T) {
	french := func(file *models.MediaFile) { file.AudioTracks[0].Language = "fr" }
	// behindTrueHD puts an English TrueHD track, the closest match of the
	// selected one, before the AAC track of file. The client plays file's HEVC
	// only from the original, so TrueHD would need the video converted too.
	behindTrueHD := func(source, file *models.MediaFile) {
		source.AudioTracks[0].Title = "Original mix"
		trueHD := file.AudioTracks[0]
		trueHD.Codec, trueHD.Title, trueHD.Language, trueHD.Default = "truehd", "Original mix", "en", false
		file.AudioTracks = append([]models.AudioTrack{trueHD}, file.AudioTracks...)
		file.CodecVideo, file.VideoTracks[0].Codec, file.VideoTracks[0].Profile = "hevc", "hevc", "main"
	}
	// beforeAC3 adds an English AC-3 track to an HEVC file. An API remux can
	// carry only that one, since it takes no AAC and HLS takes no HEVC.
	beforeAC3 := func(file *models.MediaFile) {
		file.AudioTracks = append(file.AudioTracks, models.AudioTrack{Language: "en", Codec: "ac3", Channels: 2, Layout: "stereo"})
		file.CodecVideo, file.VideoTracks[0].Codec, file.VideoTracks[0].Profile = "hevc", "hevc", "main"
	}
	for _, tc := range []struct {
		name string
		// change edits files 42, 85 and 86.
		change      func(source, high, low *models.MediaFile)
		failGrants  []int
		atLimit     bool
		workerFails bool
		pickedAudio bool
		// capKbps and estimateKbps are the client's own.
		capKbps, estimateKbps *int
		convertOnAPI          bool
		// limited wants the plan to name the proxy's learned limit.
		limited bool
		// apiRemux has the API host run remuxes, which these audio codecs suit.
		apiRemux []string
		// directEgress and remuxEgress replace proxy_only.
		directEgress, remuxEgress config.PlaybackEgressPreference
		fileID                    int // 0 when the start is refused
		audio                     int
		// delivery is empty for a direct play, or the conversion of file 42.
		delivery     playback.DeliveryV3
		refusal      string
		workerStarts int32
	}{
		{name: "lower version's grant fails", failGrants: []int{85}, fileID: 42, workerStarts: 1},
		{name: "lower version's grant fails at the transcode limit", failGrants: []int{85}, atLimit: true, fileID: 86},
		// The worker also remuxes each file, whose proxy grant fails again.
		{name: "every grant fails at the transcode limit", failGrants: []int{85, 86}, atLimit: true, refusal: transcodeLimitReachedReasonV3, workerStarts: 2},
		{name: "same track by another route before another language", failGrants: []int{85}, workerFails: true, apiRemux: []string{"aac"}, change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85, delivery: playback.DeliveryRemuxProgressiveV3, workerStarts: 1},
		// The first commit is pinned to the proxy. The policy also allows the API host.
		{name: "same track from the API host before another language", failGrants: []int{85, 85}, workerFails: true, directEgress: config.PlaybackEgressPreferProxy, change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85, workerStarts: 1},
		// The cap fits file 42, but the search keeps to the proxy's budget.
		{name: "the API host under a client cap above the proxy's budget", failGrants: []int{85, 85}, atLimit: true, directEgress: config.PlaybackEgressPreferProxy, capKbps: new(32_000), change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85},
		{name: "lower version under a client estimate above the proxy's budget", atLimit: true, convertOnAPI: true, estimateKbps: new(100_000), change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85, limited: true},
		{name: "remux relayed by the API host before another language", failGrants: []int{85}, atLimit: true, remuxEgress: config.PlaybackEgressPreferProxy, change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85, delivery: playback.DeliveryRemuxHLSV3, workerStarts: 2},
		{name: "another track by another route before another language", failGrants: []int{85}, workerFails: true, apiRemux: []string{"ac3"}, change: func(_, high, low *models.MediaFile) {
			beforeAC3(high)
			french(low)
		}, fileID: 85, audio: 1, delivery: playback.DeliveryRemuxProgressiveV3, workerStarts: 1},
		{name: "another version before a failed one's other route", failGrants: []int{85}, workerFails: true, apiRemux: []string{"aac"}, fileID: 86, workerStarts: 1},
		{name: "picked track by another route", failGrants: []int{85}, workerFails: true, pickedAudio: true, apiRemux: []string{"aac"}, change: func(_, _, low *models.MediaFile) {
			french(low)
		}, fileID: 85, delivery: playback.DeliveryRemuxProgressiveV3, workerStarts: 1},
		{name: "picked track without another route", failGrants: []int{85}, workerFails: true, pickedAudio: true, apiRemux: []string{"ac3"}, change: func(source, high, low *models.MediaFile) {
			source.AudioTracks[0].Title, high.AudioTracks[0].Title = "Original mix", "Original mix"
			beforeAC3(high)
			french(low)
		}, refusal: transcodeStartFailedReasonV3, workerStarts: 1},
		// The worker is asked for the conversion, then for each English track.
		{name: "another language after every route of the selected one", failGrants: []int{85}, workerFails: true, change: func(_, high, low *models.MediaFile) {
			high.AudioTracks = append(high.AudioTracks, high.AudioTracks[0])
			french(low)
		}, fileID: 86, workerStarts: 3},
		{name: "another language while the conversion plays", change: func(_, high, low *models.MediaFile) {
			french(high)
			french(low)
		}, fileID: 42, workerStarts: 1},
		{name: "another language is all that plays", atLimit: true, change: func(_, high, low *models.MediaFile) {
			french(high)
			french(low)
		}, fileID: 85},
		{name: "another language when the worker fails", workerFails: true, change: func(_, high, low *models.MediaFile) {
			french(high)
			french(low)
		}, fileID: 85, workerStarts: 1},
		{name: "another language for a picked track", atLimit: true, pickedAudio: true, change: func(_, high, low *models.MediaFile) {
			french(high)
			french(low)
		}, refusal: transcodeLimitReachedReasonV3},
		{name: "another language for a picked track when the worker fails", workerFails: true, pickedAudio: true, change: func(_, high, low *models.MediaFile) {
			french(high)
			french(low)
		}, refusal: transcodeStartFailedReasonV3, workerStarts: 1},
		{name: "selected language on a lower version that lacks an unselected one", atLimit: true, pickedAudio: true, change: func(source, high, _ *models.MediaFile) {
			source.AudioTracks = append(source.AudioTracks, models.AudioTrack{Language: "de", Codec: "aac", Channels: 2, Layout: "stereo"})
			french(high)
		}, fileID: 86},
		{name: "selected language that cannot start before another one", failGrants: []int{86}, atLimit: true, change: func(_, high, _ *models.MediaFile) {
			french(high)
		}, fileID: 85, workerStarts: 1},
		{name: "another track in the selected language before another language", atLimit: true, change: func(source, high, low *models.MediaFile) {
			french(high)
			behindTrueHD(source, low)
		}, fileID: 86, audio: 1},
		{name: "another language beside a track that cannot play", atLimit: true, change: func(source, high, low *models.MediaFile) {
			french(high)
			french(low)
			behindTrueHD(source, high)
			behindTrueHD(source, low)
		}, fileID: 85, audio: 1},
		{name: "another language beside a picked track that cannot play", atLimit: true, pickedAudio: true, change: func(source, high, low *models.MediaFile) {
			french(high)
			french(low)
			behindTrueHD(source, high)
			behindTrueHD(source, low)
		}, refusal: transcodeLimitReachedReasonV3},
		{name: "another language with the wrong subtitle", atLimit: true, change: func(_, high, low *models.MediaFile) {
			for _, file := range []*models.MediaFile{high, low} {
				french(file)
				embeddedTitlesV3(file, "Signs & Songs")
			}
		}, refusal: transcodeLimitReachedReasonV3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, direct := videoConversionVersionsV3(t)
			direct.Bitrate, direct.VideoTracks[0].Bitrate = 14_000, 14_000
			lower := func(id, rate int) *models.MediaFile {
				file := lowerAlternateFileV3(source)
				file.ID, file.Bitrate, file.VideoTracks[0].Bitrate = id, rate, rate
				file.Resolution, file.VideoTracks[0].Width, file.VideoTracks[0].Height = "720p", 1280, 720
				file.AudioTracks = slices.Clone(direct.AudioTracks)
				file.FilePath = filepath.Join(t.TempDir(), "lower.mp4")
				if err := os.WriteFile(file.FilePath, []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
				return file
			}
			high, low := lower(85, 8_000), lower(86, 6_000)
			files := []*models.MediaFile{source, direct, high, low}
			for _, file := range files {
				embeddedTitlesV3(file, "Full Dialog")
			}
			if tc.change != nil {
				tc.change(source, high, low)
				direct.AudioTracks = slices.Clone(source.AudioTracks)
			}
			grants := &failingGrantStoreV3{}
			for _, file := range files {
				if slices.Contains(tc.failGrants, file.ID) {
					grants.paths = append(grants.paths, file.FilePath)
				}
			}
			handler := proxyGrantVersionHandlerV3(t, grants, source, direct, high, low)
			var workerStarts atomic.Int32
			worker := remoteTranscodeNodeStubV3(t).Config.Handler
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/transcode/start" {
					workerStarts.Add(1)
					if tc.workerFails {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				worker.ServeHTTP(w, r)
			}))
			t.Cleanup(node.Close)
			useProxyConversionV3(handler, node.URL)

			_, req := videoConversionStartV3(t, source)
			hevc := req.Capabilities.VideoDecode[0]
			hevc.Codec, hevc.Profiles, hevc.Levels = "hevc", []string{"main"}, []int{123}
			req.Capabilities.VideoDecode = append(req.Capabilities.VideoDecode, hevc)
			req.Capabilities.CodecsVideo = append(req.Capabilities.CodecsVideo, "hevc")
			req.Capabilities.CodecsVideoHardware = append(req.Capabilities.CodecsVideoHardware, "hevc")
			req.SubtitleTrackIndex, req.BandwidthCapKbps = new(0), tc.capKbps
			if tc.estimateKbps != nil {
				req.BandwidthEstimateKbps, req.BandwidthEstimateSource = tc.estimateKbps, playback.BandwidthEstimateProbeV3
			}
			if tc.apiRemux != nil {
				req.Capabilities.CodecsAudio = append(req.Capabilities.CodecsAudio, "ac3")
				req.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{
					Enabled: true, SupportedOnDevice: true, Containers: []string{"mp4"},
					VideoCodecs: []string{"h264", "hevc"}, AudioDecodeCodecs: tc.apiRemux,
					Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
				}
			}
			workerConfig := handler.PlaybackConfig
			handler.PlaybackConfig = func() config.PlaybackConfig {
				cfg := workerConfig()
				cfg.Routing.DirectPlayEgress = cmp.Or(tc.directEgress, config.PlaybackEgressProxyOnly)
				cfg.Routing.RemuxEgress = cmp.Or(tc.remuxEgress, config.PlaybackEgressProxyOnly)
				if tc.convertOnAPI {
					cfg.Routing.VideoTranscodeEgress = config.PlaybackEgressAPIOnly
				}
				if tc.apiRemux != nil {
					cfg.Routing.RemuxExecution, cfg.Routing.RemuxEgress = config.PlaybackExecutionAPIOnly, config.PlaybackEgressAPIOnly
				}
				return cfg
			}
			if tc.pickedAudio {
				req.AudioTrackID = playback.TrackIDV3(source.ID, "audio", 0)
			}
			ctx, caller := prepareVersionProxyStartV3(t, handler, &req)
			sessions := handler.sessionMgr.(*playback.SessionManager)
			held := 0
			if tc.atLimit {
				sessions.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
					return playback.SessionLimits{MaxStreams: 2, MaxTranscodes: 1}, nil
				})
				if _, err := sessions.StartSession(caller.UserID, caller.ProfileID, 999, playback.PlayTranscode, false); err != nil {
					t.Fatal(err)
				}
				held = 1
			}
			started, err := handler.StartPlaybackV2(ctx, caller, req)
			dropStartedSessionV3(t, handler, started)
			if grants.fails != len(tc.failGrants) {
				t.Fatalf("%d grants failed, want one for each of files %v", grants.fails, tc.failGrants)
			}
			if got := workerStarts.Load(); got != tc.workerStarts {
				t.Fatalf("the worker was asked to start %d times, want %d", got, tc.workerStarts)
			}
			if tc.fileID == 0 {
				if err != nil || started.Terminal == nil || started.Terminal.Reason != tc.refusal {
					t.Fatalf("got plan %+v, terminal %+v, error %v; want %s", started.PlaybackPlan, started.Terminal, err, tc.refusal)
				}
				if live := sessions.GetUserSessions(caller.UserID); len(live) != held {
					t.Fatalf("%d sessions live after the refusal, want %d", len(live), held)
				}
				return
			}
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start failed: %v, terminal %+v", err, started.Terminal)
			}
			delivery := cmp.Or(tc.delivery, playback.DeliveryOriginalHTTPV3)
			if tc.fileID == source.ID {
				delivery = playback.DeliveryTranscodeHLSV3
			}
			plan := started.PlaybackPlan
			if plan.EffectiveMediaFileID != tc.fileID || plan.Delivery != delivery {
				t.Fatalf("played file %d by %s, want file %d by %s", plan.EffectiveMediaFileID, plan.Delivery, tc.fileID, delivery)
			}
			if tc.limited && plan.BandwidthLimit == nil {
				t.Fatal("the plan does not name the learned limit that lowered it")
			}
			if track := plan.SelectedTracks.Audio; track == nil || track.ID != playback.TrackIDV3(tc.fileID, "audio", tc.audio) {
				t.Fatalf("selected audio %+v, want track %d of file %d", track, tc.audio, tc.fileID)
			}
			if track := plan.SelectedTracks.Subtitle; track == nil || track.ID != playback.TrackIDV3(tc.fileID, "subtitle", 0) {
				t.Fatalf("selected subtitle %+v, want Full Dialog on file %d", track, tc.fileID)
			}
		})
	}
}

// useProxyConversionV3 makes handler convert video only on the worker at
// nodeURL and send it only through a proxy.
func useProxyConversionV3(handler *PlaybackHandler, nodeURL string) {
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{{ID: 52, URL: "http://proxy-1.example", Enabled: true, Healthy: true}})
	workers := nodepooltest.NewTranscodePool()
	workers.SetNodes([]*nodepool.Node{{ID: 53, URL: nodeURL, Enabled: true, Healthy: true}})
	handler.NodePlanner = nodepool.NewPlanner(proxies, workers)
	initialConfig := handler.PlaybackConfig
	handler.PlaybackConfig = func() config.PlaybackConfig {
		cfg := initialConfig()
		cfg.Routing.VideoTranscodeEgress = config.PlaybackEgressProxyOnly
		return cfg
	}
}

func dropStartedSessionV3(t *testing.T, handler *PlaybackHandler, started playback.DecisionResponseV3) {
	t.Helper()
	if started.SessionID != "" {
		t.Cleanup(func() { _ = handler.dropLiveSession(context.WithoutCancel(t.Context()), started.SessionID, false) })
	}
}
