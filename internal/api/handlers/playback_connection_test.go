package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
)

// connectionTestPool opens the migrated database the DB contract tests run
// against, or skips when there is none.
func connectionTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestSeekReplayKeepsLearnedLimitDB: only a request carrying observed_rebuffer
// records a limit. A client replan that repeats its kept step-down estimate has
// no source and records nothing. A seek-scoped replan replays the stored
// start request, which applyLearnedLimit may have rewritten to the limit. Only
// the client's own request may record or clear the limit, so a replay neither
// renews it nor stores a probe estimate as a new limit. A lowering that reports a lower measured
// throughput records that instead. The last case sends a seek_failure_recovery
// through the native v2 replan dispatch, which must pass the replay as one.
func TestSeekReplayKeepsLearnedLimitDB(t *testing.T) {
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("learned-limit-replay-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user) })

	h := &PlaybackHandler{Connections: &connectionstore.Store{Pool: pool}}
	requestCtx := apimw.SetClaims(WithNativeAPIV2(ctx), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess})
	requestCtx = context.WithValue(clientip.SetContext(requestCtx, "192.168.1.10"), playbackConnectionDeviceContextKey{}, "tv-1")
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(requestCtx)
	key, _ := connectionstore.Key(requestCtx, h.JWTSecret, connectionstore.ClassRegular, "")
	request := func(source string, estimate *int, control string) playback.StartRequestV3 {
		return playback.StartRequestV3{QualityPreference: playback.QualityAutoV3, ClientFeatures: []string{playback.FeatureBufferingQualityV1},
			BandwidthEstimateKbps: estimate, BandwidthEstimateSource: source, LearnedLimit: control}
	}
	stored := func() (int, time.Time, bool) {
		var kbps *int
		var observed *time.Time
		if err := pool.QueryRow(ctx, `SELECT limit_kbps, observed_at FROM playback_connections WHERE user_id = $1`, user).Scan(&kbps, &observed); err != nil {
			t.Fatal(err)
		}
		if kbps == nil || observed == nil {
			return 0, time.Time{}, false
		}
		return *kbps, *observed, true
	}

	// Only a request that would record asks whether a transcode paced it:
	// for a remote transcode that is a call to its node.
	notAsked := func() bool { t.Fatal("asked whether a transcode paced a request that records nothing"); return false }
	lowered := request(playback.BandwidthEstimateObservedRebufferV3, new(44100), "")
	if limit, err := h.applyLearnedLimit(r, &lowered, true, key, key, nil); err != nil || limit == nil || limit.Kbps != 44100 {
		t.Fatalf("client lowering: limit=%+v err=%v", limit, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at = now() - interval '1 hour' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	_, before, _ := stored()
	// A client replan that repeats the kept step-down estimate has no source:
	// it plans with min(estimate, limit) and records nothing.
	for _, tc := range []struct{ sent, planned int }{{50000, 44100}, {44100, 44100}, {30000, 30000}} {
		kept := request("", new(tc.sent), "")
		if _, err := h.applyLearnedLimit(r, &kept, true, key, key, notAsked); err != nil || kept.BandwidthEstimateKbps == nil || *kept.BandwidthEstimateKbps != tc.planned {
			t.Fatalf("kept estimate %d planned %v, want %d (err %v)", tc.sent, kept.BandwidthEstimateKbps, tc.planned, err)
		}
	}
	if kbps, observed, ok := stored(); !ok || kbps != 44100 || !observed.Equal(before) {
		t.Fatalf("a kept estimate changed the limit: kbps=%d observed=%v", kbps, observed)
	}
	probed := request(playback.BandwidthEstimateProbeV3, new(20000), "")
	if limit, err := h.applyLearnedLimit(r, &probed, true, key, key, notAsked); err != nil || limit != nil {
		t.Fatalf("lower probe: limit=%+v err=%v", limit, err)
	}
	for _, replay := range []playback.StartRequestV3{lowered, probed} {
		if _, err := h.applyLearnedLimit(r, &replay, false, key, key, notAsked); err != nil {
			t.Fatal(err)
		}
	}
	if kbps, observed, ok := stored(); !ok || kbps != 44100 || !observed.Equal(before) {
		t.Fatalf("replay changed the limit: kbps=%d observed=%v want 44100 at %v", kbps, observed, before)
	}

	cleared := request("", nil, playback.LearnedLimitClearV3)
	replayedClear := cleared
	if _, err := h.applyLearnedLimit(r, &replayedClear, false, key, key, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := stored(); !ok {
		t.Fatal("a replayed clear removed the limit")
	}
	if _, err := h.applyLearnedLimit(r, &cleared, true, key, key, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := stored(); ok {
		t.Fatal("the client's clear kept the limit")
	}
	// A lowering that measured its plan's throughput below its step-down
	// estimate plans with, and records, the throughput.
	measured := request(playback.BandwidthEstimateObservedRebufferV3, new(44100), "")
	measured.ObservedThroughputKbps = new(31000)
	if _, err := h.applyLearnedLimit(r, &measured, true, key, key, nil); err != nil {
		t.Fatal(err)
	}
	if kbps, _, _ := stored(); kbps != 31000 || *measured.BandwidthEstimateKbps != 31000 {
		t.Fatalf("measured lowering recorded %d and planned %d, want 31000", kbps, *measured.BandwidthEstimateKbps)
	}

	// A stall while the server's transcode had no lead over the client was
	// paced by the encoder, not the link: the replan still plans under its
	// estimate, but the device learns nothing from it.
	_, observedBefore, _ := stored()
	encoderBound := request(playback.BandwidthEstimateObservedRebufferV3, new(5163), "")
	if _, err := h.applyLearnedLimit(r, &encoderBound, true, key, key, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if kbps, observed, _ := stored(); kbps != 31000 || !observed.Equal(observedBefore) || *encoderBound.BandwidthEstimateKbps != 5163 {
		t.Fatalf("encoder-bound stall stored %d at %v and planned %d, want 31000 kept and 5163 planned", kbps, observed, *encoderBound.BandwidthEstimateKbps)
	}

	requireSeekRecoveryKeepsLimitV3(t, pool, user, stored)
}

// requireSeekRecoveryKeepsLimitV3 sends a seek_failure_recovery through the
// native v2 replan dispatch and fails unless it leaves the learned limit as it
// was. A stall on the same device and connection records the limit first, and
// the stored start request the recovery replays then carries it as an
// observed_rebuffer estimate.
func requireSeekRecoveryKeepsLimitV3(t *testing.T, pool *pgxpool.Pool, user int, stored func() (int, time.Time, bool)) {
	t.Helper()
	ctx := t.Context()
	handler, _, alternate, startRequest := subtitleBlockedHDRFixtureV3(t)
	handler.InstallationID = serviceInstallation
	handler.Connections = &connectionstore.Store{Pool: pool}
	stubCopySeekAnchorV3(handler)
	startRequest.ClientFeatures = append(startRequest.ClientFeatures, playback.FeatureBufferingQualityV1)
	startRequest.Capabilities.VideoDecode = append(startRequest.Capabilities.VideoDecode, v3HandlerStartRequest().Capabilities.VideoDecode[0])
	caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv-1"}
	serviceCtx := apimw.SetProfileID(apimw.SetClaims(ctx, &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
	serviceCtx = clientip.SetContext(serviceCtx, "192.168.1.10")
	started, err := handler.StartPlaybackV2(serviceCtx, caller, startRequest)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v response=%#v", err, started)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
	replan := func(i int, operation playback.ReplanOperationV3, plan *playback.PlanV3, estimate *int, source string, failure playback.FailureV3) *playback.PlanV3 {
		t.Helper()
		request := playback.ReplanRequestV3{
			ProtocolVersion: playback.ProtocolV3, Operation: operation, Failure: failure,
			PlaybackAttemptID: startRequest.PlaybackAttemptID, ReplanRequestID: fmt.Sprintf("replay-replan-%04d", i),
			FailedPlanID: plan.PlanID, PlanAttemptID: fmt.Sprintf("replay-attempt-%04d", i),
			PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, PositionSeconds: 30,
			QualityPreference: playback.QualityAutoV3, SelectedTracks: plan.SelectedTracks,
			BandwidthEstimateKbps: estimate, BandwidthEstimateSource: source,
			ClientFeatures: startRequest.ClientFeatures, Capabilities: startRequest.Capabilities, ClientPlaybackContext: startRequest.ClientPlaybackContext,
		}
		response, err := handler.ReplanPlaybackV2(serviceCtx, caller, started.SessionID, PlaybackReplanCommand{Request: request, Digest: fmt.Sprintf("replay-digest-%d", i)})
		if err != nil || response.PlaybackPlan == nil {
			t.Fatalf("%s: err=%v response=%#v", operation, err, response)
		}
		return response.PlaybackPlan
	}
	stalled := replan(0, playback.ReplanOperationQualityChangeV3, started.PlaybackPlan, new(44100), playback.BandwidthEstimateObservedRebufferV3, playback.FailureV3{})
	if stalled.EffectiveMediaFileID != alternate.ID {
		t.Fatalf("the stall played file %d, want the lower version %d", stalled.EffectiveMediaFileID, alternate.ID)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at = now() - interval '1 hour' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	_, before, _ := stored()
	recovered := replan(1, playback.ReplanOperationSeekFailureRecoveryV3, stalled, nil, "", playback.FailureV3{Classification: "decoder_failure", Message: "the seek's route failed"})
	if recovered.EffectiveMediaFileID != alternate.ID || recovered.PlanAttemptKey == stalled.PlanAttemptKey {
		t.Fatalf("seek recovery played file %d on route %s, want another route for %d", recovered.EffectiveMediaFileID, recovered.PlanAttemptKey, alternate.ID)
	}
	if kbps, observed, ok := stored(); !ok || kbps != 44100 || !observed.Equal(before) {
		t.Fatalf("seek recovery changed the limit: kbps=%d observed=%v want 44100 at %v", kbps, observed, before)
	}
}

// TestConnectionBudgetAppliesAdminCapDB: the connection endpoint reports
// Auto's budget under the administrator's bitrate cap for the caller's
// network, the cap a start would plan under.
func TestConnectionBudgetAppliesAdminCapDB(t *testing.T) {
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("connection-budget-cap-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user) })

	h := &PlaybackHandler{Connections: &connectionstore.Store{Pool: pool}, JWTSecret: "connection-budget-secret"}
	remote := clientip.SetContext(apimw.SetClaims(ctx, &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "203.0.113.7")
	if err := h.ReportPlaybackProbe(remote, "tv-1", connectionstore.ProbeResult{Kbps: 48000, Bytes: 12_000_000, DurationMS: 2000, Transport: "wifi"}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		scope *access.Scope
		want  int
	}{
		{"no cap", nil, 38400},
		{"remote cap", &access.Scope{MaxRemoteStreamBitrateKbps: 12000, MaxLocalStreamBitrateKbps: 100000}, 12000},
		{"local cap only", &access.Scope{MaxLocalStreamBitrateKbps: 8000}, 38400},
	} {
		request := remote
		if tc.scope != nil {
			request = access.SetScope(remote, *tc.scope)
		}
		state, err := h.PlaybackConnection(request, "tv-1", false)
		if err != nil || state.AutoBudgetKbps == nil || *state.AutoBudgetKbps != tc.want {
			t.Fatalf("%s: budget=%v err=%v, want %d", tc.name, state.AutoBudgetKbps, err, tc.want)
		}
	}
	// A device ID Postgres cannot store is no identity, not a failed request.
	if err := h.ReportPlaybackProbe(remote, "tv-\xff", connectionstore.ProbeResult{Kbps: 1000, Bytes: 250_000, DurationMS: 2000, Transport: "wifi"}, ""); err != nil {
		t.Fatalf("invalid device ID report: %v", err)
	}
	if state, err := h.PlaybackConnection(remote, "tv-\xff", false); err != nil || state.Probe != nil {
		t.Fatalf("invalid device ID read: probe=%+v err=%v", state.Probe, err)
	}
}

// TestLearnedLimitCarriesThroughReplansDB: a lowering records the limit, and a
// later output change that sends no estimate still plans under it from the
// store, stays on the lower version and reports bandwidth_limit.
func TestLearnedLimitCarriesThroughReplansDB(t *testing.T) {
	pool := connectionTestPool(t)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("learned-limit-replans-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM users WHERE id = $1`, user) })

	handler, _, alternate, startRequest := subtitleBlockedHDRFixtureV3(t)
	handler.InstallationID = serviceInstallation
	handler.JWTSecret = "learned-limit-replans-secret"
	handler.NodeKeys = nodeauthtest.SameKey("learned-limit-replans-secret")
	handler.Connections = &connectionstore.Store{Pool: pool}
	startRequest.ClientFeatures = append(startRequest.ClientFeatures, playback.FeatureBufferingQualityV1)
	startRequest.Capabilities.VideoDecode = append(startRequest.Capabilities.VideoDecode, v3HandlerStartRequest().Capabilities.VideoDecode[0])
	caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv-1"}
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
	ctx = clientip.SetContext(ctx, "203.0.113.7")
	started, err := handler.StartPlaybackV2(ctx, caller, startRequest)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v response=%#v", err, started)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })

	plan := started.PlaybackPlan
	for i, step := range []struct {
		operation playback.ReplanOperationV3
		estimate  *int
		source    string
	}{
		{playback.ReplanOperationQualityChangeV3, new(44100), playback.BandwidthEstimateObservedRebufferV3},
		{playback.ReplanOperationOutputChangeV3, nil, ""},
	} {
		replan := playback.ReplanRequestV3{
			ProtocolVersion: playback.ProtocolV3, Operation: step.operation,
			PlaybackAttemptID: startRequest.PlaybackAttemptID, ReplanRequestID: fmt.Sprintf("limit-replan-%04d", i),
			FailedPlanID: plan.PlanID, PlanAttemptID: fmt.Sprintf("limit-attempt-%04d", i),
			PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, PositionSeconds: 30,
			QualityPreference: playback.QualityAutoV3, SelectedTracks: plan.SelectedTracks,
			BandwidthEstimateKbps: step.estimate, BandwidthEstimateSource: step.source,
			ClientFeatures: startRequest.ClientFeatures, Capabilities: startRequest.Capabilities, ClientPlaybackContext: startRequest.ClientPlaybackContext,
		}
		response, err := handler.ReplanPlaybackV2(ctx, caller, started.SessionID, PlaybackReplanCommand{Request: replan, Digest: fmt.Sprintf("limit-digest-%d", i)})
		if err != nil || response.PlaybackPlan == nil {
			t.Fatalf("%s: err=%v response=%#v", step.operation, err, response)
		}
		plan = response.PlaybackPlan
		if plan.EffectiveMediaFileID != alternate.ID || plan.BandwidthLimit == nil || plan.BandwidthLimit.Kbps != 44100 {
			t.Fatalf("%s played file %d with bandwidth_limit %+v, want the lower version %d limited to 44100", step.operation, plan.EffectiveMediaFileID, plan.BandwidthLimit, alternate.ID)
		}
	}
}

// TestLearnedLimitMarksOnlyAStartItLoweredDB: a start under a stored limit
// reports bandwidth_limit only when it plays something lower than the same
// start would without the limit. A client that cannot decode the 4K HDR HEVC
// source plays its 1080p H.264 version either way, so the limit lowered
// nothing. A client that plays the source moves to that version only under
// the limit, unless the connection's speed-test reading already moves it.
func TestLearnedLimitMarksOnlyAStartItLoweredDB(t *testing.T) {
	pool := connectionTestPool(t)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("learned-limit-starts-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM users WHERE id = $1`, user) })

	for _, tc := range []struct {
		name          string
		decodesSource bool
		readingKbps   int
		limited       bool
	}{
		{"compatibility picks the version", false, 0, false},
		{"the limit picks the version", true, 0, true},
		{"the reading picks the version", true, 50000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, source, alternate, startRequest := subtitleBlockedHDRFixtureV3(t)
			handler.InstallationID = serviceInstallation
			handler.JWTSecret = "learned-limit-starts-secret"
			handler.NodeKeys = nodeauthtest.SameKey("learned-limit-starts-secret")
			handler.Connections = &connectionstore.Store{Pool: pool}
			startRequest.ClientFeatures = append(startRequest.ClientFeatures, playback.FeatureBufferingQualityV1)
			h264 := v3HandlerStartRequest().Capabilities.VideoDecode[0]
			if tc.decodesSource {
				startRequest.Capabilities.VideoDecode = append(startRequest.Capabilities.VideoDecode, h264)
			} else {
				startRequest.Capabilities.VideoDecode = []playback.VideoDecodeCapabilityV3{h264}
			}
			device := "tv-" + strings.ReplaceAll(tc.name, " ", "-")
			caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: device}
			ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
			ctx = clientip.SetContext(ctx, "203.0.113.7")
			reportReadingV3(t, handler, ctx, device, tc.readingKbps)
			start := func(attempt string) *playback.PlanV3 {
				request := startRequest
				request.PlaybackAttemptID = attempt
				started, err := handler.StartPlaybackV2(ctx, caller, request)
				if err != nil || started.PlaybackPlan == nil {
					t.Fatalf("start %s: err=%v response=%#v", attempt, err, started)
				}
				t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
				return started.PlaybackPlan
			}

			unlimited := start("attempt-limit-start-0001")
			want := alternate.ID
			if tc.decodesSource && tc.readingKbps == 0 {
				want = source.ID
			}
			if unlimited.EffectiveMediaFileID != want || unlimited.BandwidthLimit != nil {
				t.Fatalf("without a limit played file %d with bandwidth_limit %+v, want %d unlimited", unlimited.EffectiveMediaFileID, unlimited.BandwidthLimit, want)
			}
			key, _ := connectionstore.Key(ctx, handler.JWTSecret, connectionstore.ClassRegular, "")
			if err := handler.Connections.Observe(ctx, user, device, key, 44100); err != nil {
				t.Fatal(err)
			}
			limited := start("attempt-limit-start-0002")
			if limited.EffectiveMediaFileID != alternate.ID || (limited.BandwidthLimit != nil) != tc.limited {
				t.Fatalf("under the limit played file %d with bandwidth_limit %+v, want the lower version %d, limited=%v", limited.EffectiveMediaFileID, limited.BandwidthLimit, alternate.ID, tc.limited)
			}
		})
	}
}

// TestLearnedLimitMarksOnlyAReplanItLoweredDB: a replan reports bandwidth_limit
// only when it plays something lower than the same replan would without the
// limit. After a stall lowers Auto, a client that cannot decode the 4K HDR HEVC
// source plays its 1080p H.264 version either way, so no replan is limited. A
// client that plays the source moves to that version under the limit, and a
// later track change keeps that version, and so the label, even though the
// same track change without the limit would stay on it too. When the
// connection's speed-test reading already moves Auto to that version, the
// stall's limit lowered nothing either.
func TestLearnedLimitMarksOnlyAReplanItLoweredDB(t *testing.T) {
	pool := connectionTestPool(t)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("learned-limit-replan-marks-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM users WHERE id = $1`, user) })

	for _, tc := range []struct {
		name          string
		decodesSource bool
		readingKbps   int
		limited       bool
	}{
		{"compatibility picks the version", false, 0, false},
		{"the limit picks the version", true, 0, true},
		{"the reading picks the version", true, 50000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, source, alternate, startRequest := subtitleBlockedHDRFixtureV3(t)
			handler.InstallationID = serviceInstallation
			handler.JWTSecret = "learned-limit-replan-marks-secret"
			handler.NodeKeys = nodeauthtest.SameKey("learned-limit-replan-marks-secret")
			handler.Connections = &connectionstore.Store{Pool: pool}
			startRequest.ClientFeatures = append(startRequest.ClientFeatures, playback.FeatureBufferingQualityV1)
			h264 := v3HandlerStartRequest().Capabilities.VideoDecode[0]
			want := alternate.ID
			if tc.decodesSource {
				startRequest.Capabilities.VideoDecode = append(startRequest.Capabilities.VideoDecode, h264)
			} else {
				startRequest.Capabilities.VideoDecode = []playback.VideoDecodeCapabilityV3{h264}
			}
			if tc.decodesSource && tc.readingKbps == 0 {
				want = source.ID
			}
			caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv-" + strings.ReplaceAll(tc.name, " ", "-")}
			ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
			ctx = clientip.SetContext(ctx, "203.0.113.7")
			reportReadingV3(t, handler, ctx, caller.ConnectionDeviceID, tc.readingKbps)
			started, err := handler.StartPlaybackV2(ctx, caller, startRequest)
			if err != nil || started.PlaybackPlan == nil || started.PlaybackPlan.EffectiveMediaFileID != want {
				t.Fatalf("start: err=%v response=%#v, want file %d", err, started, want)
			}
			t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })

			plan := started.PlaybackPlan
			for i, step := range []struct {
				operation playback.ReplanOperationV3
				estimate  *int
				source    string
			}{
				{playback.ReplanOperationQualityChangeV3, new(44100), playback.BandwidthEstimateObservedRebufferV3},
				{playback.ReplanOperationTrackChangeV3, nil, ""},
				{playback.ReplanOperationOutputChangeV3, nil, ""},
			} {
				replan := playback.ReplanRequestV3{
					ProtocolVersion: playback.ProtocolV3, Operation: step.operation,
					PlaybackAttemptID: startRequest.PlaybackAttemptID, ReplanRequestID: fmt.Sprintf("marks-replan-%04d", i),
					FailedPlanID: plan.PlanID, PlanAttemptID: fmt.Sprintf("marks-attempt-%04d", i),
					PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, PositionSeconds: 30,
					QualityPreference: playback.QualityAutoV3, SelectedTracks: plan.SelectedTracks,
					BandwidthEstimateKbps: step.estimate, BandwidthEstimateSource: step.source,
					ClientFeatures: startRequest.ClientFeatures, Capabilities: startRequest.Capabilities, ClientPlaybackContext: startRequest.ClientPlaybackContext,
				}
				response, err := handler.ReplanPlaybackV2(ctx, caller, started.SessionID, PlaybackReplanCommand{Request: replan, Digest: fmt.Sprintf("marks-digest-%d", i)})
				if err != nil || response.PlaybackPlan == nil {
					t.Fatalf("%s: err=%v response=%#v", step.operation, err, response)
				}
				plan = response.PlaybackPlan
				if plan.EffectiveMediaFileID != alternate.ID || (plan.BandwidthLimit != nil) != tc.limited {
					t.Fatalf("%s played file %d with bandwidth_limit %+v, want the lower version %d, limited=%v", step.operation, plan.EffectiveMediaFileID, plan.BandwidthLimit, alternate.ID, tc.limited)
				}
			}
		})
	}
}

// A cached reading lowers Auto after start has already preferred stereo AAC
// on the large file. On the smaller file that stereo match would need conversion.
func TestAutoKeepsPlayableAudioAfterConnectionReadingDB(t *testing.T) {
	_, user, connections, _ := connectionsTestUser(t)
	large, small := v3HandlerFixtureFile(t), v3HandlerFixtureFile(t)
	large.CodecAudio, large.AudioChannels = "dts", 6
	large.AudioTracks = []models.AudioTrack{
		{Language: "en", Codec: "dts", Channels: 6, Layout: "5.1", Default: true},
		{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo"},
	}
	small.ID, small.Bitrate, small.VideoTracks[0].Bitrate = 85, 4000, 4000
	small.AudioChannels = 6
	small.AudioTracks = []models.AudioTrack{
		{Language: "en", Codec: "aac", Channels: 6, Layout: "5.1", Default: true},
		{Language: "en", Codec: "dts", Channels: 2, Layout: "stereo"},
	}
	handler := audioLimitsHandlerV3(playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}, large, large, small)
	handler.Connections, handler.JWTSecret = connections, "audio-reading-secret"
	caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv"}
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), caller.ProfileID)
	ctx = clientip.SetContext(ctx, "203.0.113.7")
	reportReadingV3(t, handler, ctx, caller.ConnectionDeviceID, 6500)
	request := v3HandlerStartRequest()
	request.ClientFeatures = append(request.ClientFeatures, playback.FeatureBufferingQualityV1)
	request.QualityPreference = playback.QualityAutoV3
	original := request.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3]
	original.ValidatedClaims = []string{playback.ClaimClientSelectedAudioTrackV3}
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassOriginalHTTPV3] = original
	request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	check := func(response playback.DecisionResponseV3, err error) *playback.PlanV3 {
		t.Helper()
		plan := response.PlaybackPlan
		if err != nil || plan == nil || plan.EffectiveMediaFileID != small.ID || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.Index == nil || *plan.SelectedTracks.Audio.Index != 0 {
			t.Fatalf("error %v, plan %+v, terminal %+v, want six-channel AAC on the smaller file", err, plan, response.Terminal)
		}
		return plan
	}
	played, err := handler.StartPlaybackV2(ctx, caller, request)
	plan := check(played, err)
	plan = check(handler.ReplanPlaybackV2(ctx, caller, played.SessionID, autoAudioQualityChangeV3(request, plan)))

	// With enough bandwidth again, matching the smaller file's six-channel
	// AAC by channel count would select DTS instead of the playable stereo AAC.
	reportReadingV3(t, handler, ctx, caller.ConnectionDeviceID, 20000)
	change := autoAudioQualityChangeV3(request, plan)
	change.Request.ReplanRequestID = "return-to-original"
	change.Request.PlanAttemptID = "original-attempt"
	change.Request.BandwidthCapKbps = nil
	change.Digest = "return-to-original-digest"
	restored, err := handler.ReplanPlaybackV2(ctx, caller, played.SessionID, change)
	plan = restored.PlaybackPlan
	if err != nil || plan == nil {
		t.Fatalf("return to original: error %v, terminal %+v", err, restored.Terminal)
	}
	if plan.EffectiveMediaFileID != large.ID || plan.SelectedTracks.Audio == nil || plan.SelectedTracks.Audio.ID != playback.TrackIDV3(large.ID, "audio", 1) {
		t.Fatalf("file %d, audio %+v, want stereo AAC on the original file", plan.EffectiveMediaFileID, plan.SelectedTracks.Audio)
	}
}

// reportReadingV3 stores a speed test for device, or nothing for zero.
func reportReadingV3(t *testing.T, h *PlaybackHandler, ctx context.Context, device string, kbps int) {
	t.Helper()
	if kbps == 0 {
		return
	}
	if err := h.ReportPlaybackProbe(ctx, device, connectionstore.ProbeResult{Kbps: kbps, Bytes: 3000000, DurationMS: 500, Transport: "ethernet"}, ""); err != nil {
		t.Fatal(err)
	}
}

// TestConnectionReadingsDB: a plan summary's throughput becomes the
// connection's playback sample, a nonsense figure does not, a probe keeps its
// lower bound, and only readings within their lifetime count toward the
// budget, though both are still returned. Only current readings stand in for
// a missing Auto estimate.
func TestConnectionReadingsDB(t *testing.T) {
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("connection-readings-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user) })

	connections := &connectionstore.Store{Pool: pool}
	h := &PlaybackHandler{Connections: connections, JWTSecret: "connection-readings-secret", NodeKeys: nodeauthtest.SameKey("connection-readings-secret")}
	remote := clientip.SetContext(apimw.SetClaims(ctx, &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "203.0.113.7")
	key, _ := connectionstore.Key(remote, h.JWTSecret, connectionstore.ClassRegular, "")
	if err := h.ReportPlaybackProbe(remote, "tv-1", connectionstore.ProbeResult{Kbps: 48000, Bytes: 3000000, DurationMS: 500, Transport: "ethernet", LowerBound: true}, ""); err != nil {
		t.Fatal(err)
	}
	summary := func(throughput string) {
		event := playback.RouteEventRecordV3{RouteEventV3: playback.RouteEventV3{Event: playback.RouteEventPlanSummaryV3, PlanID: "plan-1", Diagnostics: map[string]string{"throughput_kbps": throughput}},
			EventID: fmt.Sprintf("summary-%s-%d", throughput, time.Now().UnixNano()), UserID: user, ConnectionDeviceID: "tv-1", ConnectionKey: key, ReceivedAt: time.Now(), SampleLifetime: 7 * 24 * time.Hour}
		recordRouteEventV3(playback.NewMemoryPlanStoreV3(), event, connections)
	}
	for _, nonsense := range []string{"fast", "0", "99", "2000000"} {
		summary(nonsense)
	}
	state, err := h.PlaybackConnection(remote, "tv-1", false)
	if err != nil || state.PlaybackSample != nil || state.Probe == nil || !state.Probe.LowerBound || state.AutoBudgetKbps == nil || *state.AutoBudgetKbps != 38400 {
		t.Fatalf("before a sample: %+v (%v)", state, err)
	}
	summary("60000")
	state, err = h.PlaybackConnection(remote, "tv-1", false)
	if err != nil || state.PlaybackSample == nil || state.PlaybackSample.Kbps != 60000 || state.AutoBudgetKbps == nil || *state.AutoBudgetKbps != 48000 {
		t.Fatalf("with a 60000 sample: %+v (%v)", state, err)
	}
	// An Auto start or replan without an estimate plans under that reading, as
	// a probe estimate; one that carries an estimate or ignores the learned
	// limit (as a Cast start does) keeps what it sent.
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.WithValue(WithNativeAPIV2(remote), playbackConnectionDeviceContextKey{}, "tv-1"))
	estimated := func(estimate *int, control string) *int {
		t.Helper()
		req := playback.StartRequestV3{QualityPreference: playback.QualityAutoV3, ClientFeatures: []string{playback.FeatureBufferingQualityV1}, BandwidthEstimateKbps: estimate, LearnedLimit: control}
		if err := h.applyConnectionReading(r, &req, key); err != nil {
			t.Fatal(err)
		}
		if req.BandwidthEstimateKbps != nil && estimate == nil && req.BandwidthEstimateSource != playback.BandwidthEstimateProbeV3 {
			t.Fatalf("reading sent as %q, want a probe estimate", req.BandwidthEstimateSource)
		}
		return req.BandwidthEstimateKbps
	}
	if got := estimated(nil, ""); got == nil || *got != 60000 {
		t.Fatalf("missing estimate planned under %v, want the 60000 reading", got)
	}
	if got := estimated(new(20000), ""); *got != 20000 {
		t.Fatalf("sent estimate replaced by %d", *got)
	}
	if got := estimated(nil, playback.LearnedLimitIgnoreV3); got != nil {
		t.Fatalf("ignore planned under %d, want no estimate", *got)
	}
	// Past the 7-day lifetime the probe is still shown but no longer counts.
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET measured_at = now() - interval '8 days', sample_at = now() - interval '8 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	state, err = h.PlaybackConnection(remote, "tv-1", false)
	if err != nil || state.Probe == nil || state.PlaybackSample == nil || state.AutoBudgetKbps != nil {
		t.Fatalf("expired readings: %+v (%v)", state, err)
	}
	if got := estimated(nil, ""); got != nil {
		t.Fatalf("expired readings planned under %d, want no estimate", *got)
	}
	requireDirectReadingsV3(t, pool, user, connections, h.JWTSecret)
}

// requireDirectReadingsV3 covers the direct connection class: readings keep
// to the transport that carried them, a reading from an earlier path
// generation is dropped, and a start plans under the key of the transport it
// asked for.
func requireDirectReadingsV3(t *testing.T, pool *pgxpool.Pool, user int, connections *connectionstore.Store, secret string) {
	t.Helper()
	ctx := t.Context()
	const directKey = "direct:path-record-1"
	state := &directStateV3{enrolled: true, generation: 3, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: directKey, PathGeneration: 3}}
	sessions := playback.NewSessionManager(0, 0)
	h := NewPlaybackHandler(sessions)
	h.Connections, h.JWTSecret, h.DirectState = connections, secret, state
	// The attempts carry the attribution a start writes: one plan on the
	// direct path at generation 3, one on a regular proxy.
	attempts := playback.NewMemoryPlanStoreV3()
	h.PlanStoreV3 = attempts
	for _, attempt := range []struct {
		session, plan string
		entry         playback.PlanAttributionEntryV3
	}{
		{"session-direct", "plan-direct", playback.PlanAttributionEntryV3{PlanID: "plan-direct", MediaTransport: playback.MediaTransportDirectV3, PathGeneration: 3}},
		{"session-proxy", "plan-proxy", playback.PlanAttributionEntryV3{PlanID: "plan-proxy", MediaTransport: playback.MediaTransportRegularV3}},
	} {
		if err := attempts.SaveAttempt(ctx, playback.AttemptRecordV3{
			PlaybackAttemptID: "attempt-" + attempt.session, SessionID: attempt.session, UserID: user, ProfileID: "profile-1",
			CurrentPlanID: attempt.plan, ExpiresAt: time.Now().Add(time.Hour),
			PlanAttribution: playback.StartPlanAttribution(&attempt.entry),
		}); err != nil {
			t.Fatal(err)
		}
	}
	remote := clientip.SetContext(apimw.SetClaims(ctx, &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "203.0.113.7")
	regularKey, _ := connectionstore.Key(remote, secret, connectionstore.ClassRegular, "")
	// sampleKey is the key a plan summary reporting plan on session is sampled under.
	sampleKey := func(session, plan string) string {
		t.Helper()
		identity, err := attempts.GetAttemptPlanIdentity(ctx, session, plan)
		if err != nil {
			t.Fatal(err)
		}
		return h.sampleConnectionKeyV3(remote, user, "tv-1", identity)
	}
	report := func(key string, kbps int) {
		t.Helper()
		event := playback.RouteEventRecordV3{RouteEventV3: playback.RouteEventV3{Event: playback.RouteEventPlanSummaryV3, PlanID: "plan-direct", Diagnostics: map[string]string{"throughput_kbps": strconv.Itoa(kbps)}},
			EventID: fmt.Sprintf("direct-%d-%d", kbps, time.Now().UnixNano()), UserID: user, ConnectionDeviceID: "tv-1", ConnectionKey: key, ReceivedAt: time.Now(), SampleLifetime: 7 * 24 * time.Hour}
		recordRouteEventV3(playback.NewMemoryPlanStoreV3(), event, connections)
	}
	sampleOf := func(key string) (int, string) {
		t.Helper()
		c, err := connections.Connection(ctx, user, "tv-1", key)
		if err != nil || c == nil || c.PlaybackSample == nil {
			return 0, ""
		}
		return c.PlaybackSample.Kbps, c.Connection
	}

	// (a) A direct API plan's reading and a regular proxy plan's reading stay
	// in separate entries, each under its own class label.
	directSampleKey := sampleKey("session-direct", "plan-direct")
	proxySampleKey := sampleKey("session-proxy", "plan-proxy")
	if directSampleKey != directKey || proxySampleKey != regularKey {
		t.Fatalf("sample keys %q and %q, want the direct key and the regular key", directSampleKey, proxySampleKey)
	}
	report(directSampleKey, 90000)
	report(proxySampleKey, 61000)
	if kbps, label := sampleOf(directKey); kbps != 90000 || label != "direct" {
		t.Fatalf("direct entry = %d (%s), want 90000 (direct)", kbps, label)
	}
	if kbps, label := sampleOf(regularKey); kbps != 61000 || label != "remote" {
		t.Fatalf("regular entry = %d (%s), want 61000 (remote)", kbps, label)
	}

	// (b) The path was replaced after the plan started: its reading belongs to
	// a connection that no longer exists and is dropped.
	state.device.PathGeneration = 4
	if key := sampleKey("session-direct", "plan-direct"); key != "" {
		t.Fatalf("a reading from an earlier path generation kept key %q", key)
	}
	report(sampleKey("session-direct", "plan-direct"), 99000)
	if kbps, _ := sampleOf(directKey); kbps != 90000 {
		t.Fatalf("a stale-generation reading changed the direct entry to %d", kbps)
	}
	state.device.PathGeneration = 3

	// (c) One API host with a pinned LAN route and a live direct path: the
	// route keys as local and the path as direct, with different speeds stored
	// for each. A regular start plans with local, a direct start with direct.
	// The direct sample counts only beside a probe, which it raises.
	if err := connections.ReportSample(ctx, user, "tv-1", "local", 30000, 7*24*time.Hour, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := connections.ReportProbe(ctx, user, "tv-1", directKey, connectionstore.ProbeResult{Kbps: 45000, Bytes: 3000000, DurationMS: 500, Transport: "wifi"}, 0); err != nil {
		t.Fatal(err)
	}
	lan := clientip.SetContext(apimw.SetClaims(WithNativeAPIV2(ctx), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "192.168.1.10")
	lan = context.WithValue(lan, playbackConnectionDeviceContextKey{}, "tv-1")
	onDirectPath := netaccess.WithPath(lan, netaccess.Path{Direct: &netaccess.DirectPath{HostID: "api", PeerKey: "nodekey:peer", UserID: user, DeviceID: "tv-1", Class: "direct"}})
	for name, base := range map[string]context.Context{"on the LAN route": lan, "on the direct path": onDirectPath} {
		for transport, want := range map[string]int{playback.MediaTransportRegularV3: 30000, playback.MediaTransportDirectV3: 90000} {
			r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(h.withDirectRequestV3(base, user, transport, true))
			req := playback.StartRequestV3{QualityPreference: playback.QualityAutoV3, ClientFeatures: []string{playback.FeatureBufferingQualityV1}}
			if err := h.applyConnectionReading(r, &req, h.connectionKeyV3(r.Context(), mediaHostAPI)); err != nil {
				t.Fatal(err)
			}
			got := 0 // no estimate
			if req.BandwidthEstimateKbps != nil {
				got = *req.BandwidthEstimateKbps
			}
			if got != want {
				t.Fatalf("%s, %s start planned under %d, want %d", name, transport, got, want)
			}
		}
	}
}

// TestSampleKeyFollowsTheReportedPlan: a plan summary's throughput sample is
// keyed by the transport the reported plan was served on, which the attempt's
// stored attribution says, not by the session's current transport. A plan the
// attribution holds once is keyed by that entry; a plan it does not hold, holds
// twice or holds in a value that is not current has no key, so no sample is
// written for it.
func TestSampleKeyFollowsTheReportedPlan(t *testing.T) {
	const secret, directKey = "sample-key-secret", "direct:path-record-1"
	ctx := clientip.SetContext(apimw.SetClaims(t.Context(), &auth.Claims{UserID: 1, Role: "user", TokenType: auth.TokenTypeAccess}), "203.0.113.7")
	regularKey, _ := connectionstore.Key(ctx, secret, connectionstore.ClassRegular, "")
	entry := func(plan, transport string, generation uint64) playback.PlanAttributionEntryV3 {
		return playback.PlanAttributionEntryV3{PlanID: plan, MediaTransport: transport, PathGeneration: generation}
	}
	const direct, regular = playback.MediaTransportDirectV3, playback.MediaTransportRegularV3
	current := func(plans ...playback.PlanAttributionEntryV3) *playback.PlanAttributionV3 {
		return &playback.PlanAttributionV3{Rev: "replan-2", Plans: plans}
	}
	for _, tc := range []struct {
		name string
		// attribution is the stored value, whose Rev is replan-2; the row's
		// current_replan_request_id is currentRev.
		attribution *playback.PlanAttributionV3
		currentRev  string
		reported    string
		// byAttempt resolves the attempt by playback_attempt_id, as a summary
		// without session_id does.
		byAttempt bool
		// generation is the device's current path generation; notEnrolled and
		// noDirectState configure the device read.
		generation                 uint64
		notEnrolled, noDirectState bool
		want                       string
	}{
		{name: "no stored value", attribution: nil, currentRev: "replan-2", reported: "plan-1", generation: 7, want: ""},
		{name: "a value that is not current", attribution: current(entry("plan-1", regular, 0)), currentRev: "replan-3", reported: "plan-1", generation: 7, want: ""},
		{name: "the plan is not in the value", attribution: current(entry("plan-2", regular, 0)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: ""},
		{name: "one regular entry", attribution: current(entry("plan-1", regular, 0)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: regularKey},
		{name: "one direct entry at the device's generation", attribution: current(entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: directKey},
		{name: "one direct entry after the path was replaced", attribution: current(entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", generation: 8, want: ""},
		{name: "one direct entry on a device that is not enrolled", attribution: current(entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", generation: 7, notEnrolled: true, want: ""},
		{name: "a plan served direct and regular", attribution: current(entry("plan-1", direct, 7), entry("plan-1", regular, 0)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: ""},
		{name: "a plan served direct at two generations", attribution: current(entry("plan-1", direct, 6), entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: ""},
		{name: "a different recipe: the late summary of the direct plan", attribution: current(entry("plan-1", direct, 7), entry("plan-2", regular, 0)), currentRev: "replan-2", reported: "plan-1", generation: 7, want: directKey},
		{name: "a different recipe: the summary of the regular plan", attribution: current(entry("plan-1", direct, 7), entry("plan-2", regular, 0)), currentRev: "replan-2", reported: "plan-2", generation: 7, want: regularKey},
		{name: "a summary without session_id, resolved by attempt", attribution: current(entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", byAttempt: true, generation: 7, want: directKey},
		{name: "direct state not configured", attribution: current(entry("plan-1", direct, 7)), currentRev: "replan-2", reported: "plan-1", generation: 7, noDirectState: true, want: regularKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := playback.NewMemoryPlanStoreV3()
			record := playback.AttemptRecordV3{
				PlaybackAttemptID: "attempt-0001", SessionID: "session-0001", UserID: 1, ProfileID: "profile-1",
				CurrentPlanID: tc.reported, CurrentReplanRequestID: tc.currentRev, ExpiresAt: time.Now().Add(time.Hour),
				PlanAttribution: tc.attribution,
			}
			if err := store.SaveAttempt(ctx, record); err != nil {
				t.Fatal(err)
			}
			h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
			h.JWTSecret, h.PlanStoreV3 = secret, store
			if !tc.noDirectState {
				h.DirectState = &directStateV3{enrolled: !tc.notEnrolled, generation: tc.generation,
					device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: directKey, PathGeneration: tc.generation}}
			}
			var identity *playback.AttemptPlanIdentityV3
			var err error
			if tc.byAttempt {
				identity, err = store.GetAttemptPlanIdentityByPlaybackAttemptID(ctx, "attempt-0001", tc.reported)
			} else {
				identity, err = store.GetAttemptPlanIdentity(ctx, "session-0001", tc.reported)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := h.sampleConnectionKeyV3(ctx, 1, "tv-1", identity); got != tc.want {
				t.Fatalf("sample key for plan %s = %q, want %q", tc.reported, got, tc.want)
			}
		})
	}
}

// A transcode on a remote node is judged by the node that runs it. When the
// core cannot get that answer, the node may be gone or failing, which stalls
// the client whatever its link: the stall counts as the server's and no limit
// is learned from it. So does any node on the route the replan found not
// answering, and an HLS session whose transcode runs nowhere the replica can
// see. A session with no transcode, such as direct play, still records.
func TestTranscodeOutputBoundAsksTheRemoteNode(t *testing.T) {
	const transportID = "session-remote-plan0001"
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		unreachable bool
		// deadProxy is an egress proxy the replan found not answering.
		deadProxy bool
		local     bool
		hls       bool
		// direct is original-file playback, which has no transcode.
		direct bool
		// gone is a playback session removed while the replan ran.
		gone        bool
		progressive bool
		want        bool
	}{
		{name: "node reports the client waiting on the encoder", status: http.StatusOK, body: `{"output_bound":true}`, want: true},
		{name: "node reports the encoder ahead", status: http.StatusOK, body: `{"output_bound":false}`, want: false},
		{name: "node does not run the transport", status: http.StatusNotFound, want: true},
		{name: "node fails the read", status: http.StatusServiceUnavailable, want: true},
		{name: "node answers garbage", status: http.StatusOK, body: `not json`, want: true},
		{name: "replan found the node unreachable", status: http.StatusOK, body: `{"output_bound":false}`, unreachable: true, want: true},
		{name: "direct play with no transcode on this replica or a node", local: true, direct: true, want: false},
		{name: "direct play through an egress proxy the replan found unreachable", local: true, direct: true, deadProxy: true, want: true},
		// The session plays HLS, but its transcode is on no node and not on
		// this replica, as while it is being rebuilt: the answer is unknown.
		{name: "HLS session with no transcode on this replica or a node", local: true, hls: true, want: true},
		{name: "playback session gone while the replan ran", local: true, gone: true, want: true},
		{name: "remote progressive remux on a node the replan found unreachable", status: http.StatusNotFound, progressive: true, unreachable: true, want: true},
		// A progressive remux has no segment lead, as on this replica, and
		// its request may already have ended, so the node is not asked.
		{name: "remote progressive remux", status: http.StatusNotFound, progressive: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked, signed bool
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = r.Method == http.MethodGet && r.URL.Path == "/transcode/"+transportID+"/output-bound"
				signed = nodeauthtest.Signed(r, "test-secret")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer node.Close()
			manager := playback.NewSessionManager(0, 0)
			session := &playback.Session{ID: "session-remote", UserID: 7, ProfileID: "profile-1", PlayMethod: playback.PlayTranscode}
			if !tc.local {
				session.TranscodeNodeURL, session.TranscodeTransportID = node.URL, transportID
			}
			if tc.progressive {
				session.OutputContainer, session.OutputProtocol = playback.OutputContainerFMP4, playback.OutputProtocolHTTP
			}
			if tc.direct {
				session.PlayMethod, session.OutputProtocol = playback.PlayDirect, playback.OutputProtocolHTTP
			}
			if tc.hls {
				session.OutputProtocol = playback.OutputProtocolHLS
			}
			if !tc.gone {
				manager.RegisterReconstructed(session)
			}
			handler := newKeyedPlaybackHandler(manager)
			var unreachable map[string]struct{}
			if tc.unreachable {
				unreachable = map[string]struct{}{node.URL: {}}
			}
			if tc.deadProxy {
				unreachable = map[string]struct{}{"http://egress-proxy.invalid": {}}
			}

			if got := handler.transcodeOutputBoundV3(t.Context(), session.ID, unreachable); got != tc.want {
				t.Fatalf("output bound = %v, want %v", got, tc.want)
			}
			if wantAsked := !tc.local && !tc.unreachable && !tc.progressive; asked != wantAsked || (asked && !signed) {
				t.Fatalf("node asked = %v (signed %v), want asked %v and signed", asked, signed, wantAsked)
			}
		})
	}
}

func TestPlaybackRecoveryDiagnosticsParsing(t *testing.T) {
	if kbps, ok := playbackHeadroomKbpsV3(map[string]string{"headroom_kbps": "99"}); ok || kbps != 0 {
		t.Fatalf("below floor headroom = (%d, %v), want (0, false)", kbps, ok)
	}
	if kbps, ok := playbackHeadroomKbpsV3(map[string]string{"headroom_kbps": "1000001"}); ok || kbps != 0 {
		t.Fatalf("above ceiling headroom = (%d, %v), want (0, false)", kbps, ok)
	}
	if kbps, ok := playbackHeadroomKbpsV3(map[string]string{"headroom_kbps": "42000"}); !ok || kbps != 42000 {
		t.Fatalf("valid headroom = (%d, %v), want (42000, true)", kbps, ok)
	}
	if d, ok := playbackCleanPlayedV3(map[string]string{"clean_played_ms": "119999"}); ok || d != 0 {
		t.Fatalf("below min clean_played_ms = (%v, %v), want (0, false)", d, ok)
	}
	if d, ok := playbackCleanPlayedV3(map[string]string{"clean_played_ms": "86400001"}); ok || d != 0 {
		t.Fatalf("above max clean_played_ms = (%v, %v), want (0, false)", d, ok)
	}
	if d, ok := playbackCleanPlayedV3(map[string]string{"clean_played_ms": "120000"}); !ok || d != 2*time.Minute {
		t.Fatalf("valid clean_played_ms = (%v, %v), want (2m, true)", d, ok)
	}
}

func TestNativeServerFeaturesIncludeConnectionRecovery(t *testing.T) {
	decision := withNativeServerFeaturesV3(playback.DecisionResponseV3{
		ProtocolVersion: playback.ProtocolV3,
		ServerFeatures:  playback.ServerFeaturesV3(),
	})
	if !playback.HasFeatureV3(decision.ServerFeatures, playback.FeatureConnectionRecoveryV1) {
		t.Fatalf("decision server_features omits %q: %v", playback.FeatureConnectionRecoveryV1, decision.ServerFeatures)
	}

	h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	h.InstallationID = "11111111-1111-4111-8111-111111111111"
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: 7, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
	caps, err := h.PlaybackCapabilities(ctx, 7, "profile-1")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, f := range caps.Features {
		if f == playback.FeatureConnectionRecoveryV1 {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("capabilities advertised %q %d times, want 1: %v", playback.FeatureConnectionRecoveryV1, count, caps.Features)
	}
}

func TestRecoveryEndBoundV3(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 10, 0, 0, time.UTC)
	entry := []playback.PlanAttributionEntryV3{{PlanID: "plan-1", MediaTransport: playback.MediaTransportRegularV3}}
	const clean = 3 * time.Minute

	stoppedAt := now.Add(-5 * time.Minute)
	pausedAt := now.Add(-4 * time.Minute)
	supersededAt := now.Add(-2 * time.Minute)
	sessionID := "22222222-2222-4222-8222-222222222222"
	id := func(mut func(*playback.AttemptPlanIdentityV3)) *playback.AttemptPlanIdentityV3 {
		v := &playback.AttemptPlanIdentityV3{
			Trusted: true, Entries: entry, CurrentPlanID: "plan-1",
			CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-5 * time.Second),
		}
		if mut != nil {
			mut(v)
		}
		return v
	}

	for _, tc := range []struct {
		name     string
		identity *playback.AttemptPlanIdentityV3
		wantOK   bool
		wantEnd  time.Time
	}{
		{"untrusted attribution rejected", id(func(v *playback.AttemptPlanIdentityV3) { v.Trusted = false }), false, time.Time{}},
		{"live active current plan uses DB now", id(nil), true, time.Time{}},
		{"live idle attempt older than freshness window rejected", id(func(v *playback.AttemptPlanIdentityV3) { v.UpdatedAt = now.Add(-2 * time.Minute) }), false, time.Time{}},
		{"stopped attempt anchors end to stopped_at", id(func(v *playback.AttemptPlanIdentityV3) {
			v.SessionID, v.Stopped, v.StopID = sessionID, true, "33333333-3333-4333-8333-333333333333"
			v.StoppedAt, v.UpdatedAt = &stoppedAt, stoppedAt
		}), true, stoppedAt},
		{"paused attempt anchors end to paused_at", id(func(v *playback.AttemptPlanIdentityV3) { v.PausedAt = &pausedAt }), true, pausedAt},
		{"superseded plan anchors end to superseded_at", id(func(v *playback.AttemptPlanIdentityV3) {
			v.CurrentPlanID, v.SupersededAt = "plan-2", &supersededAt
		}), true, supersededAt},
		{"superseded plan without recorded replan timestamp rejected", id(func(v *playback.AttemptPlanIdentityV3) { v.CurrentPlanID = "plan-2" }), false, time.Time{}},
		{"plan adopted again after a replan replaced it anchors end to the first replacement", id(func(v *playback.AttemptPlanIdentityV3) {
			v.SupersededAt = &supersededAt
		}), true, supersededAt},
		{"paused-timeout reaped attempt rejected", id(func(v *playback.AttemptPlanIdentityV3) {
			v.SessionID, v.Stopped, v.StopID, v.StoppedAt = sessionID, true, pausedTimeoutStopID(sessionID), &stoppedAt
		}), false, time.Time{}},
		{"stalled attempt cannot prove recent recovery", id(func(v *playback.AttemptPlanIdentityV3) {
			v.CreatedAt = now.Add(-time.Hour)
			v.SessionID, v.Stopped, v.StopID, v.StoppedAt = sessionID, true, stalledStopID(sessionID), &stoppedAt
		}), false, time.Time{}},
		{"idle-expired reaped attempt rejected", id(func(v *playback.AttemptPlanIdentityV3) {
			v.SessionID, v.Stopped, v.StopID, v.StoppedAt = sessionID, true, expiredStopID(sessionID), &stoppedAt
		}), false, time.Time{}},
		{"clean_played exceeding attempt lifetime rejected", id(func(v *playback.AttemptPlanIdentityV3) { v.CreatedAt = now.Add(-1 * time.Minute) }), false, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endAt, ok := recoveryEndBoundV3(tc.identity, "plan-1", clean, now)
			if ok != tc.wantOK || !endAt.Equal(tc.wantEnd) {
				t.Fatalf("recoveryEndBoundV3 = (%v, %v), want (%v, %v)", endAt, ok, tc.wantEnd, tc.wantOK)
			}
		})
	}
}

func checkPlanSummarySampleDedup(t *testing.T, reqCtx context.Context, h *PlaybackHandler, store *playback.MemoryPlanStoreV3, base playback.RouteEventRecordV3) {
	t.Helper()
	ctx := t.Context()
	untrusted := &playback.AttemptPlanIdentityV3{Trusted: false}
	dbNow := func() time.Time {
		t.Helper()
		var now time.Time
		if err := h.Connections.Pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	legacyRec := base
	legacyRec.EventID = "44444444-4444-4444-8444-444444444444"
	legacyRec.ReceivedAt = time.Now().UTC()
	legacyRec.ObservedAt = dbNow()
	legacyRec.Diagnostics = map[string]string{"throughput_kbps": "15000"}
	h.applyPlanSummaryConnectionUpdatesV3(reqCtx, &legacyRec, untrusted)
	if !legacyRec.SampleApplied {
		t.Fatal("expected SampleApplied to be true after synchronous ReportSample")
	}
	if c, err := h.Connections.Connection(ctx, base.UserID, base.ConnectionDeviceID, base.ConnectionKey); err != nil || c == nil || c.PlaybackSample == nil || c.PlaybackSample.Kbps != 15000 {
		t.Fatalf("legacy summary sample = %+v err=%v, want 15000", c, err)
	}
	if err := h.Connections.ReportProbe(ctx, base.UserID, base.ConnectionDeviceID, base.ConnectionKey, connectionstore.ProbeResult{Kbps: 12000, Bytes: 1_000_000, DurationMS: 600, Transport: "wifi", Manual: true}, 0); err != nil {
		t.Fatal(err)
	}
	recordRouteEventV3(store, legacyRec, h.Connections)
	if c, err := h.Connections.Connection(ctx, base.UserID, base.ConnectionDeviceID, base.ConnectionKey); err != nil || c == nil || c.PlaybackSample != nil {
		t.Fatalf("queued recordRouteEventV3 restored sample cleared by manual speed test: %+v err=%v", c, err)
	}
	// A retry whose synchronous write failed yields to the Test speed run
	// after its summary arrived...
	fallbackRec := legacyRec
	fallbackRec.EventID = "55555555-5555-4555-8555-555555555555"
	fallbackRec.SampleApplied = false
	recordRouteEventV3(store, fallbackRec, h.Connections)
	if c, err := h.Connections.Connection(ctx, base.UserID, base.ConnectionDeviceID, base.ConnectionKey); err != nil || c == nil || c.PlaybackSample != nil {
		t.Fatalf("fallback sample write after a later manual speed test = %+v err=%v, want no sample", c, err)
	}
	// ...but writes a summary that arrived after it.
	laterRec := fallbackRec
	laterRec.EventID = "99999999-9999-4999-8999-999999999999"
	laterRec.ObservedAt = dbNow()
	recordRouteEventV3(store, laterRec, h.Connections)
	if c, err := h.Connections.Connection(ctx, base.UserID, base.ConnectionDeviceID, base.ConnectionKey); err != nil || c == nil || c.PlaybackSample == nil || c.PlaybackSample.Kbps != 15000 {
		t.Fatalf("fallback sample write = %+v err=%v, want 15000", c, err)
	}
}

func checkPlanSummaryEventIDRetryIdempotency(t *testing.T, reqCtx context.Context, h *PlaybackHandler, store *playback.MemoryPlanStoreV3, user int, device, key string) {
	t.Helper()
	ctx := t.Context()
	attemptID := "attempt-retry-recovery-01"
	sessionID := "66666666-6666-4666-8666-666666666666"
	if err := store.SaveAttempt(ctx, playback.AttemptRecordV3{
		PlaybackAttemptID: attemptID, SessionID: sessionID, UserID: user, ProfileID: "profile-1",
		CurrentPlanID: "plan-retry", ExpiresAt: time.Now().Add(time.Hour),
		PlanAttribution: playback.StartPlanAttribution(&playback.PlanAttributionEntryV3{PlanID: "plan-retry", MediaTransport: playback.MediaTransportRegularV3}),
	}); err != nil {
		t.Fatal(err)
	}
	caller := PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: h.InstallationID, ConnectionDeviceID: device}
	cmd := PlaybackRouteEventCommand{
		EventID: "77777777-7777-4777-8777-777777777777",
		Event: playback.RouteEventV3{
			ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: attemptID, SessionID: sessionID,
			PlanID: "plan-retry", Event: playback.RouteEventPlanSummaryV3,
			Diagnostics: map[string]string{"throughput_kbps": "55000"},
		},
	}
	if err := h.ReportRouteEventV2(reqCtx, caller, cmd); err != nil {
		t.Fatal(err)
	}
	if err := h.Connections.ReportProbe(ctx, user, device, key, connectionstore.ProbeResult{Kbps: 12000, Bytes: 1_000_000, DurationMS: 600, Transport: "wifi", Manual: true}, 0); err != nil {
		t.Fatal(err)
	}
	// Retrying the same event_id after a lost 202 must not restore the cleared sample.
	if err := h.ReportRouteEventV2(reqCtx, caller, cmd); err != nil {
		t.Fatal(err)
	}
	if c, err := h.Connections.Connection(ctx, user, device, key); err != nil || c == nil || c.PlaybackSample != nil {
		t.Fatalf("retried plan_summary restored sample cleared by manual speed test: %+v err=%v", c, err)
	}
}

// TestPlanSummaryRecoveryDB verifies synchronous recovery on plan_summary:
// trusted single-entry plans lift learned limits without polluting the 7-day
// playback_sample, untrusted plans cannot clear a limit, delayed summaries
// anchored to stopped_at cannot clear newer limits, and synchronous sample
// writes plus event_id retries stay idempotent across manual speed tests.
func TestPlanSummaryRecoveryDB(t *testing.T) {
	pool := connectionTestPool(t)
	ctx := t.Context()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("plan-summary-recovery-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, user) })

	store := playback.NewMemoryPlanStoreV3()
	h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	h.InstallationID = serviceInstallation
	h.JWTSecret, h.PlanStoreV3, h.Connections = "plan-summary-recovery-secret", store, &connectionstore.Store{Pool: pool}

	reqCtx := clientip.SetContext(apimw.SetProfileID(apimw.SetClaims(ctx, &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1"), "203.0.113.11")
	key, _ := connectionstore.Key(reqCtx, h.JWTSecret, connectionstore.ClassRegular, "")
	const device = "tv-recovery"

	seedLimit5mAgo := func() {
		t.Helper()
		if err := h.Connections.Observe(ctx, user, device, key, 10000); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at = now() - interval '5 minutes', limit_expiry_observed_at = now() - interval '5 minutes', limit_expires_at = now() + interval '15 minutes' WHERE user_id = $1`, user); err != nil {
			t.Fatal(err)
		}
	}
	seedLimit5mAgo()

	rec := playback.RouteEventRecordV3{
		RouteEventV3: playback.RouteEventV3{
			Event:       playback.RouteEventPlanSummaryV3,
			PlanID:      "plan-1",
			Diagnostics: map[string]string{"headroom_kbps": "20000", "clean_played_ms": "180000"},
		},
		UserID: user, ConnectionDeviceID: device, ConnectionKey: key, SampleLifetime: 7 * 24 * time.Hour,
	}
	h.applyPlanSummaryConnectionUpdatesV3(reqCtx, &rec, &playback.AttemptPlanIdentityV3{Trusted: false})
	if c, err := h.Connections.Connection(ctx, user, device, key); err != nil || c == nil || c.LearnedLimit == nil {
		t.Fatalf("untrusted summary cleared limit: conn=%+v err=%v", c, err)
	}

	checkPlanSummarySampleDedup(t, reqCtx, h, store, rec)
	seedLimit5mAgo()

	var dbNow time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	stoppedOld := dbNow.Add(-6 * time.Minute)
	delayedRec := rec
	h.applyPlanSummaryConnectionUpdatesV3(reqCtx, &delayedRec, &playback.AttemptPlanIdentityV3{
		Trusted: true, CurrentPlanID: "plan-1", CreatedAt: dbNow.Add(-15 * time.Minute),
		StoppedAt: &stoppedOld, UpdatedAt: stoppedOld, ReadAt: dbNow,
		Entries: []playback.PlanAttributionEntryV3{{PlanID: "plan-1", MediaTransport: playback.MediaTransportRegularV3}},
	})
	if c, err := h.Connections.Connection(ctx, user, device, key); err != nil || c == nil || c.LearnedLimit == nil {
		t.Fatalf("delayed summary cleared newer limit: conn=%+v err=%v", c, err)
	}

	liveRec := rec
	h.applyPlanSummaryConnectionUpdatesV3(reqCtx, &liveRec, &playback.AttemptPlanIdentityV3{
		Trusted: true, CurrentPlanID: "plan-1", CreatedAt: dbNow.Add(-10 * time.Minute),
		UpdatedAt: dbNow.Add(-5 * time.Second), ReadAt: dbNow,
		Entries: []playback.PlanAttributionEntryV3{{PlanID: "plan-1", MediaTransport: playback.MediaTransportRegularV3}},
	})
	c, err := h.Connections.Connection(ctx, user, device, key)
	if err != nil || c == nil || c.LearnedLimit != nil || c.PlaybackSample == nil || c.PlaybackSample.Kbps != 15000 {
		t.Fatalf("recovery state = %+v err=%v, want cleared limit and preserved 15000 sample", c, err)
	}
	checkPlanSummaryEventIDRetryIdempotency(t, reqCtx, h, store, user, device, key)
	checkPlanSummaryQueueFull(t, reqCtx, h, store, user, device, key)
}

// checkPlanSummaryQueueFull: a summary whose event_id is committed is finished
// inline when the route-event queue is full, since a retry would stop at the
// dedup and lose it.
func checkPlanSummaryQueueFull(t *testing.T, reqCtx context.Context, h *PlaybackHandler, store *playback.MemoryPlanStoreV3, user int, device, key string) {
	t.Helper()
	full := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	full.InstallationID, full.JWTSecret, full.PlanStoreV3, full.Connections = h.InstallationID, h.JWTSecret, store, h.Connections
	// An unbuffered queue nobody reads is always full.
	full.v3EventOnce.Do(func() { full.v3EventQueue = make(chan playback.RouteEventRecordV3) })
	cmd := PlaybackRouteEventCommand{
		EventID: "88888888-8888-4888-8888-888888888888",
		Event: playback.RouteEventV3{
			ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: "attempt-retry-recovery-01", SessionID: "66666666-6666-4666-8666-666666666666",
			PlanID: "plan-retry", Event: playback.RouteEventPlanSummaryV3,
			Diagnostics: map[string]string{"played_ms": "4242"},
		},
	}
	if err := full.ReportRouteEventV2(reqCtx, PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: h.InstallationID, ConnectionDeviceID: device}, cmd); err != nil {
		t.Fatal(err)
	}
	if c, err := h.Connections.Connection(t.Context(), user, device, key); err != nil || c == nil || c.PlanSummary == nil || c.PlanSummary.Diagnostics["played_ms"] != "4242" {
		t.Fatalf("summary with a full queue = %+v err=%v, want it written inline", c, err)
	}
}
