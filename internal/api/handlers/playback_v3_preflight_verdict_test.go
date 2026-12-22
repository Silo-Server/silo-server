package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

func preflightRejectedTransportErrorV3() *transportErrorV3 {
	return toneMapExecutionTransportErrorV3(
		fmt.Errorf("%w: decoded frame metadata does not match pq fallback", tonemap.ErrSourcePreflightRejected),
		"Failed to start the playback transport.",
	)
}

func ineligibleExecutorTransportErrorV3() *transportErrorV3 {
	return &transportErrorV3{
		reason: capabilityUnavailableReasonV3, message: "No available transcode executor can run the selected tone-map recipe.",
		retryable: true, cause: errors.New("executor lacks hardware pq tone mapping"), executorIneligible: true,
	}
}

func foldTransportErrorsV3(errs ...*transportErrorV3) *transportErrorV3 {
	var combined *transportErrorV3
	for _, err := range errs {
		combined = combineTransportErrorsV3(combined, err)
	}
	return combined
}

// TestCombineTransportErrorsV3IneligibleExecutorKeepsSourceVerdict covers
// #2266: a route skipped because its executor can't tone-map the source must
// not turn a final preflight rejection into a retryable, generic failure.
func TestCombineTransportErrorsV3IneligibleExecutorKeepsSourceVerdict(t *testing.T) {
	for name, got := range map[string]*transportErrorV3{
		"rejection then skip": combineTransportErrorsV3(preflightRejectedTransportErrorV3(), ineligibleExecutorTransportErrorV3()),
		"skip then rejection": combineTransportErrorsV3(ineligibleExecutorTransportErrorV3(), preflightRejectedTransportErrorV3()),
		// The reported start: two nodes reject the file, the API's executor
		// lacks hardware PQ tone mapping, the nodes reject it again, and the
		// API's software fallback rejects it too.
		"reported sequence": foldTransportErrorsV3(
			preflightRejectedTransportErrorV3(), preflightRejectedTransportErrorV3(), ineligibleExecutorTransportErrorV3(),
			preflightRejectedTransportErrorV3(), preflightRejectedTransportErrorV3(), preflightRejectedTransportErrorV3(),
		),
	} {
		t.Run(name, func(t *testing.T) {
			if got == nil || got.retryable || got.executorIneligible || got.reason != transcodeStartFailedReasonV3 || got.message != sourcePreflightRejectedMessageV3 {
				t.Fatalf("combined error = %#v, want the final preflight rejection", got)
			}
			if !errors.Is(got.cause, tonemap.ErrSourcePreflightRejected) || !strings.Contains(got.cause.Error(), "lacks hardware pq") {
				t.Fatalf("combined cause = %v, want both causes kept", got.cause)
			}
		})
	}

	onlySkipped := combineTransportErrorsV3(ineligibleExecutorTransportErrorV3(), ineligibleExecutorTransportErrorV3())
	if !onlySkipped.retryable || !onlySkipped.executorIneligible || onlySkipped.reason != capabilityUnavailableReasonV3 {
		t.Fatalf("only skipped routes = %#v, want a retryable capability failure", onlySkipped)
	}

	transient := toneMapExecutionTransportErrorV3(playback.ErrToneMapSourceValidationUnavailable, "Failed to start the playback transport.")
	if got := combineTransportErrorsV3(ineligibleExecutorTransportErrorV3(), transient); !got.retryable || got.reason != transcodeStartFailedReasonV3 {
		t.Fatalf("skip and transient failure = %#v, want the retryable transient failure", got)
	}

	// Two routes that both ran, one transient and one rejecting the file: a
	// retry may still work, so the result stays retryable and doesn't say it
	// won't, whichever ran last.
	for name, got := range map[string]*transportErrorV3{
		"transient then rejection": combineTransportErrorsV3(transient, preflightRejectedTransportErrorV3()),
		"rejection then transient": combineTransportErrorsV3(preflightRejectedTransportErrorV3(), transient),
	} {
		if !got.retryable || got.message == sourcePreflightRejectedMessageV3 || !errors.Is(got.cause, tonemap.ErrSourcePreflightRejected) {
			t.Fatalf("%s = %#v, want a retryable result without the final-verdict message", name, got)
		}
	}
}

// TestExhaustedRoutesErrorV3KeepsFinalPreflightRejection keeps a rejection
// final when the route loop runs out of attempts, and leaves every other
// exhausted loop retryable.
func TestExhaustedRoutesErrorV3KeepsFinalPreflightRejection(t *testing.T) {
	rejected := preflightRejectedTransportErrorV3()
	if got := exhaustedRoutesErrorV3(rejected); got != rejected {
		t.Fatalf("exhausted after a rejection = %#v, want the rejection", got)
	}
	transient := toneMapExecutionTransportErrorV3(playback.ErrToneMapSourceValidationUnavailable, "Failed to start the playback transport.")
	stale := toneMapExecutionTransportErrorV3(tonemap.ErrSourceRevisionChanged, "Failed to start the playback transport.")
	for name, lastErr := range map[string]*transportErrorV3{"none": nil, "transient": transient, "stale source": stale} {
		if got := exhaustedRoutesErrorV3(lastErr); got.reason != "route_preparation_failed" || !got.retryable {
			t.Fatalf("exhausted after %s = %#v, want a retryable route_preparation_failed", name, got)
		}
	}
}

// TestValidateLocalTransportCapabilitiesV3MarksOnlyDefiniteMismatchIneligible
// keeps a failed or slow capability read retryable in its own right.
func TestValidateLocalTransportCapabilitiesV3MarksOnlyDefiniteMismatchIneligible(t *testing.T) {
	toneMap := playback.TransformationV3{
		Name: playback.TransformationHDRToSDRToneMapV3, Executor: playback.ExecutorServerV3,
		RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
	}
	result := playback.PlannerResultV3{
		Plan:        &playback.PlanV3{Transformations: []playback.TransformationV3{toneMap}},
		ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ,
	}
	for name, tc := range map[string]struct {
		probe            func(context.Context, string, string, string) (tonemap.ProbeResult, error)
		registryProbeErr error
		wantIneligible   bool
	}{
		"executor lacks the source kind": {
			probe: func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
				return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{{
					Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
					SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
				}}}, nil
			},
			wantIneligible: true,
		},
		"Vulkan has not finished hardware PQ": {
			probe: func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
				var result tonemap.ProbeResult
				result.MarkVulkanTimeout(tonemap.SourcePQ)
				return result, nil
			},
		},
		"capability probe timed out": {
			probe: func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
				return tonemap.ProbeResult{}, context.DeadlineExceeded
			},
		},
		"transformation probe timed out": {
			probe: func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
				return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{{
					Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
					SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
				}}}, nil
			},
			registryProbeErr: context.DeadlineExceeded,
		},
	} {
		t.Run(name, func(t *testing.T) {
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.PlaybackConfig = func() config.PlaybackConfig {
				return config.PlaybackConfig{HWAccel: playback.HWAccelNone, TranscodeEnabled: true}
			}
			if tc.registryProbeErr != nil {
				handler.v3RegistryProbe = func(context.Context, string, tonemap.Capabilities) (*playback.TransformationRegistryV3, error) {
					return playback.NewTransformationRegistryV3(nil), tc.registryProbeErr
				}
			} else {
				presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{{
					Name: playback.TransformationHDRToSDRToneMapV3, RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3, Available: true,
				}}))
			}
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{
				config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
				config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
			}}
			handler.v3ToneMapProbe = tc.probe
			transportErr := handler.validateLocalTransportCapabilitiesV3(context.Background(), result)
			if transportErr == nil || !transportErr.retryable || transportErr.executorIneligible != tc.wantIneligible {
				t.Fatalf("validation error = %#v, want retryable with executorIneligible=%t", transportErr, tc.wantIneligible)
			}
		})
	}
}

// The API cannot tone-map PQ here, so only the remote node can run
// either recipe. A refusal the node tags as its mount's rules it out for
// both. An untagged 409, from an older node or a text subtitle the node
// could not stage, keeps the software retry.
func TestPrepareTransportV3RemoteToneMapRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		code       string
		proxyOnly  bool
		wantStarts int32
	}{
		{"mount mismatch", http.StatusConflict, transcodenode.MountMismatchCode, false, 1},
		{"proxy-only routing without a pinned retry", http.StatusConflict, transcodenode.MountMismatchCode, true, 1},
		{"untagged conflict", http.StatusConflict, "", false, 2},
		{"mount not answering", http.StatusServiceUnavailable, transcodenode.MountUnresponsiveCode, false, 1},
		{"unclassified refusal", http.StatusServiceUnavailable, "", false, 2},
		{"hardware unavailable", http.StatusServiceUnavailable, transcodenode.ToneMapExecutorUnavailableCode, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			starts, err := refusedToneMapStartV3(t, tonemap.ModeHardware, tc.status, tc.code, tc.proxyOnly)
			if starts != tc.wantStarts {
				t.Fatalf("node starts = %d, want %d", starts, tc.wantStarts)
			}
			if tc.proxyOnly && err != nil && err.routeRefusal {
				t.Fatalf("worker refusal was reported as a routing failure: %v", err)
			}
			if err == nil || !err.retryable {
				t.Fatalf("want retryable start failure, got %v", err)
			}
		})
	}
}

// An ineligible local executor must preserve the node's final verdict (#2266).
func TestPrepareTransportV3IneligibleLocalExecutorKeepsPreflightRejection(t *testing.T) {
	_, transportErr := refusedToneMapStartV3(t, tonemap.ModeSoftware, http.StatusUnprocessableEntity, transcodenode.ToneMapSourcePreflightRejectedCode, false)
	if transportErr == nil || transportErr.retryable || transportErr.reason != transcodeStartFailedReasonV3 ||
		transportErr.message != sourcePreflightRejectedMessageV3 || !errors.Is(transportErr.cause, tonemap.ErrSourcePreflightRejected) {
		t.Fatalf("transport error = %#v, want the node's final preflight rejection", transportErr)
	}
}

func refusedToneMapStartV3(t *testing.T, mode tonemap.Mode, status int, code string, proxyOnly bool) (int32, *transportErrorV3) {
	t.Helper()
	required := []playback.TransformationV3{
		{Name: playback.TransformationVideoToH264V3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3},
		{Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3},
		{Name: playback.TransformationHDRToSDRToneMapV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3},
	}
	var nodeStarts atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: required, ToneMapCapabilities: tonemap.Capabilities{{
				Mode: tonemap.ModeHardware, Backend: tonemap.BackendNVENC, Filter: tonemap.HardwareFilterCUDA,
				SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
			}, {
				Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
				SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			nodeStarts.Add(1)
			if code == transcodenode.MountMismatchCode || code == transcodenode.MountUnresponsiveCode {
				w.Header().Set(transcodenode.SourceErrorHeader, code)
			} else if code != "" {
				w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, code)
			}
			w.WriteHeader(status)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer node.Close()

	transcodes := nodepooltest.NewTranscodePool()
	transcodes.SetNodes([]*nodepool.Node{{URL: node.URL, Enabled: true, Healthy: true}})
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.JWTSecret = "test-secret"
	handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	proxies := nodepool.NewProxyPool()
	policy := config.DefaultPlaybackRoutingPolicy()
	if proxyOnly {
		proxies.SetNodes([]*nodepool.Node{{ID: 41, URL: testLANProxyURL, Enabled: true, Healthy: true}})
		policy.VideoTranscodeEgress = config.PlaybackEgressProxyOnly
	}
	handler.NodePlanner = nodepool.NewPlanner(proxies, transcodes)
	handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{HWAccel: playback.HWAccelNone, TranscodeEnabled: true, Routing: policy}
	}
	specs := make([]playback.TransformationSpecV3, 0, len(required))
	for _, transformation := range required {
		specs = append(specs, playback.TransformationSpecV3{Name: transformation.Name, RecipeVersion: transformation.RecipeVersion, Available: true})
	}
	presetLocalRegistryV3(handler, playback.NewTransformationRegistryV3(specs))
	handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
	}}
	var localProbes atomic.Int32
	handler.v3ToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		localProbes.Add(1)
		return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{{
			Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
			SourceKinds: []tonemap.SourceKind{tonemap.SourceHLG},
		}}}, nil
	}
	file := stableToneMapTransportFileV3(t)
	result := playback.PlannerResultV3{
		Plan:       &playback.PlanV3{PlanID: "plan:ineligible-local", Delivery: playback.DeliveryTranscodeHLSV3, Transformations: required},
		PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetBitrateKbps: file.Bitrate,
		SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1,
		ToneMapPolicy: tonemap.PolicyHardwareThenSoftware, ToneMapMode: mode, ToneMapSourceKind: tonemap.SourcePQ,
		ToneMapRecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3, ToneMapSourceRevision: tonemap.RevisionForFile(file),
	}

	_, transportErr := handler.prepareTransportV3(
		httptest.NewRequest(http.MethodPost, "/", nil),
		&playback.Session{ID: "session-ineligible-local", UserID: 7, ProfileID: "profile-1"},
		file,
		result,
		mediaAuthModeV3{},
	)
	if (!proxyOnly && localProbes.Load() == 0) || nodeStarts.Load() == 0 {
		t.Fatalf("route loop did not reach both executors: local probes %d, node starts %d", localProbes.Load(), nodeStarts.Load())
	}
	return nodeStarts.Load(), transportErr
}
