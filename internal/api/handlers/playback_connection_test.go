package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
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
	// A probe can expire during playback. The newer sample still describes
	// that play, but it cannot set the next start's estimate or budget.
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET measured_at = now() - interval '8 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	state, err = h.PlaybackConnection(remote, "tv-1", false)
	if err != nil || state.Probe == nil || state.PlaybackSample == nil || state.PlaybackSample.Kbps != 60000 || state.AutoBudgetKbps != nil {
		t.Errorf("expired probe with a current sample: %+v (%v)", state, err)
	}
	if got := estimated(nil, ""); got != nil {
		t.Errorf("playback sample alone supplied a %d estimate", *got)
	}
	if got := estimated(new(60000), ""); got == nil || *got != 60000 {
		t.Errorf("lost a client estimate equal to the sample")
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET sample_at = now() - interval '8 days' WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	state, err = h.PlaybackConnection(remote, "tv-1", false)
	if err != nil || state.Probe == nil || state.PlaybackSample == nil || state.AutoBudgetKbps != nil {
		t.Fatalf("expired readings: %+v (%v)", state, err)
	}
	if got := estimated(nil, ""); got != nil {
		t.Fatalf("expired readings planned under %d, want no estimate", *got)
	}
}
