package connectionstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

func TestConnectionIdentity(t *testing.T) {
	key := func(ip, secret string) string {
		k, _ := Key(clientip.SetContext(context.Background(), ip), secret, ClassRegular, "")
		return k
	}
	if key("192.168.1.1", "secret") != "local" || key("::1", "secret") != "local" {
		t.Fatal("private address must be local")
	}
	a := key("2001:db8:1234:abcd::1", "secret")
	if a != key("2001:db8:1234:abcd::2", "secret") {
		t.Fatal("IPv6 rotations must share the /64 key")
	}
	if a == key("2001:db8:1234:abce::1", "secret") || a == key("2001:db8:1234:abcd::1", "other") {
		t.Fatal("prefix and secret must isolate keys")
	}
	if strings.Contains(a, "2001") || !strings.HasPrefix(a, "remote:") || len(a) != 71 {
		t.Fatalf("unexpected opaque key %q", a)
	}
	if key("invalid", "secret") != "" || key("8.8.8.8", "") != "" {
		t.Fatal("unknown identity must not share a key")
	}
}

// The direct class keys a connection by the device's direct key and nothing
// else; the regular class never reads the direct path, so an N4 request keys
// like any other request from the same address.
func TestConnectionKeyClasses(t *testing.T) {
	ctx := clientip.SetContext(context.Background(), "203.0.113.7")
	regular, label := Key(ctx, "secret", ClassRegular, "")
	if !strings.HasPrefix(regular, "remote:") || label != labelRemote {
		t.Fatalf("regular key = %q (%s)", regular, label)
	}
	viaDirect := netaccess.WithPath(ctx, netaccess.Path{Direct: &netaccess.DirectPath{HostID: "api", PeerKey: "nodekey:peer", UserID: 7, DeviceID: "tv-1", Class: "direct"}})
	if got, gotLabel := Key(viaDirect, "secret", ClassRegular, "ignored"); got != regular || gotLabel != label {
		t.Fatalf("a request on the direct path keyed %q (%s), want the regular key %q", got, gotLabel, regular)
	}
	// A LAN address stays local when the request also rides the direct path:
	// the regular key never reads Path.Direct.
	lan := clientip.SetContext(context.Background(), "192.168.1.10")
	local, _ := Key(lan, "secret", ClassRegular, "")
	lanDirect := netaccess.WithPath(lan, netaccess.Path{Direct: &netaccess.DirectPath{HostID: "api", PeerKey: "nodekey:peer", UserID: 7, DeviceID: "tv-1", Class: "direct"}})
	if got, _ := Key(lanDirect, "secret", ClassRegular, ""); got != local || local != labelLocal {
		t.Fatalf("a LAN request on the direct path keyed %q, want %q (plain LAN key %q)", got, labelLocal, local)
	}
	direct, label := Key(ctx, "secret", ClassDirect, "direct:abc")
	if direct != "direct:abc" || label != labelDirect {
		t.Fatalf("direct key = %q (%s)", direct, label)
	}
	if key, label := Key(ctx, "secret", ClassDirect, ""); key != "" || label != labelDirect {
		t.Fatalf("an unresolved direct path got key %q (%s), want none", key, label)
	}
}

func TestStoreLifecycle(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, fmt.Sprintf("connection-test-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) }()
	s := &Store{Pool: pool}
	if err := s.Observe(ctx, user, "device", "local", 44100); err != nil {
		t.Fatal(err)
	}
	limit, err := s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.Kbps != 44100 || limit.ExpiresAt.Sub(limit.ObservedAt) != LimitTTLStrike1 {
		t.Fatalf("read: %+v %v", limit, err)
	}
	other, err := s.Get(ctx, user, "other", "local")
	if err != nil || other != nil {
		t.Fatal("device isolation failed")
	}
	// A second lowering within LimitStrikeCooldown stays on Strike 1.
	if err := s.Observe(ctx, user, "device", "local", 22120); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.Kbps != 22120 || limit.ExpiresAt.Sub(limit.ObservedAt) != LimitTTLStrike1 {
		t.Fatalf("cooldown dedup: %+v %v", limit, err)
	}
	// A lowering after LimitStrikeCooldown escalates to Strike 2 (4h), then Strike 3 (24h).
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET strike_observed_at=now()-interval '25 minutes' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(ctx, user, "device", "local", 18000); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.ExpiresAt.Sub(limit.ObservedAt) != LimitTTLStrike2 {
		t.Fatalf("strike 2 TTL: %+v %v", limit, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET strike_observed_at=now()-interval '25 minutes' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(ctx, user, "device", "local", 15000); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.ExpiresAt.Sub(limit.ObservedAt) != LimitTTLStrike3 {
		t.Fatalf("strike 3 TTL: %+v %v", limit, err)
	}
	// Rolling-deploy fallback: an older replica writing observed_at without
	// updating limit_expires_at or limit_expiry_observed_at honors the legacy
	// 24h TTL — even when the earlier observation's limit_expires_at is still
	// in the future, so the new observation never inherits an early expiry.
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now()-interval '5 minutes', limit_expiry_observed_at=now()-interval '5 minutes', limit_expires_at=now()+interval '15 minutes' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now() WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.ExpiresAt.Sub(limit.ObservedAt) != TTL {
		t.Fatalf("legacy write during future expiry inherited early TTL: %+v %v", limit, err)
	}
	if c, err := s.Connection(ctx, user, "device", "local"); err != nil || c == nil || c.LearnedLimit == nil || c.LearnedLimit.ExpiresAt.Sub(c.LearnedLimit.ObservedAt) != TTL {
		t.Fatalf("Connection() legacy write during future expiry: %+v %v", c, err)
	}
	// Legacy replica writing observed_at after an earlier expiry already passed.
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now(), limit_expiry_observed_at=now()-interval '2 hours', limit_expires_at=now()-interval '1 hour' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit == nil || limit.ExpiresAt.Sub(limit.ObservedAt) != TTL {
		t.Fatalf("legacy fallback TTL after past expiry: %+v %v", limit, err)
	}
	// Strike 1 short expiry is honored when limit_expiry_observed_at matches observed_at.
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now()-interval '25 minutes', limit_expiry_observed_at=now()-interval '25 minutes', limit_expires_at=now()-interval '5 minutes' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit != nil {
		t.Fatalf("expired strike 1 limit applied: %+v %v", limit, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now()-interval '8 days', limit_expiry_observed_at=now()-interval '8 days', limit_expires_at=now()-interval '7 days' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit != nil {
		t.Fatal("expired limit applied")
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET updated_at=now()-interval '31 days' WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM playback_connections WHERE user_id=$1`, user).Scan(&count); err != nil || count != 0 {
		t.Fatal("retention failed", err)
	}
	if err := s.Observe(ctx, user, "device", "local", 44100); err != nil {
		t.Fatal(err)
	}
	checkResetPreservesObservations(t, s, user)
	checkManualTest(t, s, user)
	checkPlaybackRecovery(t, s, pool, user)
	if err := s.Observe(ctx, user, "device", "local", 44100); err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(ctx, user, "other", "local", 44100); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteDevices(ctx, user, []string{"device"}); err != nil {
		t.Fatal(err)
	}
	limit, err = s.Get(ctx, user, "device", "local")
	if err != nil || limit != nil {
		t.Fatal("device deletion retained limit")
	}
	if other, err := s.Get(ctx, user, "other", "local"); err != nil || other == nil {
		t.Fatal("device deletion removed another device's limit", err)
	}
}

func TestBudgetVectors(t *testing.T) {
	data, err := os.ReadFile("../../../docs/design/schemas/buffering-quality/v1/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Cases []struct {
			Name   string `json:"name"`
			Probe  int    `json:"probe_kbps"`
			Sample int    `json:"playback_sample_kbps"`
			Limit  int    `json:"learned_limit_kbps"`
			Cap    int    `json:"admin_cap_kbps"`
			Want   *int   `json:"expected_kbps"`
		} `json:"connection_budget_cases"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) == 0 {
		t.Fatal("no connection vectors")
	}
	for _, v := range vectors.Cases {
		t.Run(v.Name, func(t *testing.T) {
			var p *Probe
			var sample *Sample
			var l *Limit
			if v.Probe > 0 {
				p = &Probe{Kbps: v.Probe}
			}
			if v.Sample > 0 {
				sample = &Sample{Kbps: v.Sample}
			}
			if v.Limit > 0 {
				l = &Limit{Kbps: v.Limit}
			}
			got := Budget(p, sample, l, v.Cap)
			if (got == nil) != (v.Want == nil) || (got != nil && *got != *v.Want) {
				t.Fatalf("budget=%v want=%v", got, v.Want)
			}
		})
	}
}

func checkResetPreservesObservations(t *testing.T, s *Store, user int) {
	t.Helper()
	ctx := t.Context()
	if err := s.ReportProbe(ctx, user, "device", "local", ProbeResult{Kbps: 48000, Bytes: 12000000, DurationMS: 2000, Transport: "wifi"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportSummary(ctx, user, "device", "local", PlanSummary{PlanID: "plan-1", ReportedAt: time.Now(), Diagnostics: map[string]string{"stall_count": "2"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.List(ctx, user, "device")
	if err != nil || len(rows) != 1 || rows[0].LearnedLimit == nil || rows[0].LearnedLimit.Kbps != 44100 || rows[0].LearnedLimit.ExpiresAt.Sub(rows[0].LearnedLimit.ObservedAt) != LimitTTLStrike1 {
		t.Fatalf("admin view lost the limit: %+v %v", rows, err)
	}
	if err := s.Clear(ctx, user, "device", "local"); err != nil {
		t.Fatal(err)
	}
	limit, err := s.Get(ctx, user, "device", "local")
	if err != nil || limit != nil {
		t.Fatal("reset failed")
	}
	rows, err = s.List(ctx, user, "device")
	if err != nil || len(rows) != 1 || rows[0].LearnedLimit != nil || rows[0].Probe == nil || rows[0].Probe.Kbps != 48000 || rows[0].PlanSummary == nil {
		t.Fatalf("reset lost observations: %+v %v", rows, err)
	}
}

// checkManualTest: a manual test clears the playback sample, and the learned
// limit (with strikes) when faster than the limit; an automatic test keeps the
// sample and clears the limit (retaining strikes) only when at least 25% faster.
func checkManualTest(t *testing.T, s *Store, user int) {
	t.Helper()
	ctx := t.Context()
	for _, step := range []struct {
		kbps         int
		manual, kept bool
	}{
		{kbps: 50000, kept: true},
		{kbps: 60000, kept: false},
		{kbps: 44100, manual: true, kept: true},
		{kbps: 60000, manual: true, kept: false},
	} {
		if err := s.Clear(ctx, user, "device", "local"); err != nil {
			t.Fatal(err)
		}
		if err := s.Observe(ctx, user, "device", "local", 44100); err != nil {
			t.Fatal(err)
		}
		if err := s.ReportSample(ctx, user, "device", "local", 90000, 7*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := s.ReportProbe(ctx, user, "device", "local", ProbeResult{Kbps: step.kbps, Bytes: 1, DurationMS: 1, Transport: "wifi", Manual: step.manual}); err != nil {
			t.Fatal(err)
		}
		if limit, err := s.Get(ctx, user, "device", "local"); err != nil || (limit != nil) != step.kept {
			t.Fatalf("after a %d kbps test (manual %v): limit %+v (%v), want kept %v", step.kbps, step.manual, limit, err, step.kept)
		}
		if c, err := s.Connection(ctx, user, "device", "local"); err != nil || c == nil || (c.PlaybackSample != nil) == step.manual {
			t.Fatalf("after a %d kbps test (manual %v): row %+v (%v), want the sample kept only after an automatic test", step.kbps, step.manual, c, err)
		}
	}
}

func checkPlaybackRecovery(t *testing.T, s *Store, pool *pgxpool.Pool, user int) {
	t.Helper()
	ctx := t.Context()
	if err := s.Clear(ctx, user, "device", "local"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportProbe(ctx, user, "device", "local", ProbeResult{Kbps: 10000, Bytes: 1000000, DurationMS: 800, Transport: "wifi", LowerBound: false}); err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(ctx, user, "device", "local", 10000); err != nil {
		t.Fatal(err)
	}
	// A fresh limit observed 10 seconds ago must NOT be cleared by a 2-minute
	// clean window (out-of-order late summary guard).
	if err := s.ReportPlaybackRecovery(ctx, user, "device", "local", 80000, 2*time.Minute, 100000, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if limit, err := s.Get(ctx, user, "device", "local"); err != nil || limit == nil {
		t.Fatalf("late summary cleared a newer limit: %+v (%v)", limit, err)
	}
	// A delayed summary whose playback ended 8 minutes ago must NOT clear a
	// limit or probe recorded 5 minutes ago (even though 5m > 2m before now).
	if _, err := pool.Exec(ctx, `UPDATE playback_connections SET observed_at=now()-interval '5 minutes', limit_expiry_observed_at=now()-interval '5 minutes', limit_expires_at=now()+interval '15 minutes', measured_at=now()-interval '5 minutes', sample_kbps=NULL, sample_at=NULL WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	var ended8mAgo time.Time
	if err := pool.QueryRow(ctx, `SELECT now() - interval '8 minutes'`).Scan(&ended8mAgo); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportPlaybackRecovery(ctx, user, "device", "local", 80000, 2*time.Minute, 100000, ended8mAgo); err != nil {
		t.Fatal(err)
	}
	if c, err := s.Connection(ctx, user, "device", "local"); err != nil || c == nil || c.LearnedLimit == nil || c.Probe == nil {
		t.Fatalf("delayed summary cleared newer constraint: %+v (%v)", c, err)
	}
	// Once both limit and slow probe predate the clean window, headroom clears
	// both without writing headroom into playback_sample.
	if err := s.ReportPlaybackRecovery(ctx, user, "device", "local", 80000, 2*time.Minute, 100000, time.Time{}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Connection(ctx, user, "device", "local")
	if err != nil || c == nil || c.LearnedLimit != nil || c.Probe != nil || c.PlaybackSample != nil {
		t.Fatalf("recovery state = %+v (%v), want limit/probe cleared and sample nil", c, err)
	}
}

func TestRetestAfterAndRecoveryThreshold(t *testing.T) {
	if got := RecoveryThresholdKbps(10000); got != 12500 {
		t.Fatalf("threshold(10000) = %d, want 12500", got)
	}
	if got := RecoveryThresholdKbps(10001); got != 12502 {
		t.Fatalf("threshold(10001) = %d, want 12502", got)
	}
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute)
	const maxAge = 7 * 24 * time.Hour

	// Unconstrained fast settled probe: no retest_after.
	if got := RetestAfter(&Probe{Kbps: 100000, MeasuredAt: t0}, nil, nil, 80000, true, maxAge); got != nil {
		t.Fatalf("fast probe got retest_after %v, want nil", got)
	}
	// Automatic probes disabled: no retest_after.
	if got := RetestAfter(&Probe{Kbps: 10000, MeasuredAt: t0}, nil, &Limit{Kbps: 8000, ObservedAt: t0}, 80000, false, maxAge); got != nil {
		t.Fatalf("automatic off got retest_after %v, want nil", got)
	}
	// Sub-target settled probe: retest after 30 minutes.
	if got := RetestAfter(&Probe{Kbps: 10000, MeasuredAt: t0}, nil, nil, 80000, true, maxAge); got == nil || !got.Equal(t0.Add(RetestCooldown)) {
		t.Fatalf("slow probe retest_after = %v, want %v", got, t0.Add(RetestCooldown))
	}
	// Sub-target probe outweighed by fast playback sample: unconstrained.
	if got := RetestAfter(&Probe{Kbps: 10000, MeasuredAt: t0}, &Sample{Kbps: 90000, MeasuredAt: t0}, nil, 80000, true, maxAge); got != nil {
		t.Fatalf("sample>=target got retest_after %v, want nil", got)
	}
	// Active learned limit with a newer failed recovery probe: anchor uses the newer probe timestamp.
	if got := RetestAfter(&Probe{Kbps: 10000, MeasuredAt: t1}, nil, &Limit{Kbps: 12000, ObservedAt: t0}, 80000, true, maxAge); got == nil || !got.Equal(t1.Add(RetestCooldown)) {
		t.Fatalf("limit+newer probe retest_after = %v, want %v", got, t1.Add(RetestCooldown))
	}
	// Active learned limit with an older fast probe: anchor uses limit.ObservedAt.
	if got := RetestAfter(&Probe{Kbps: 200000, MeasuredAt: t0}, nil, &Limit{Kbps: 12000, ObservedAt: t1}, 80000, true, maxAge); got == nil || !got.Equal(t1.Add(RetestCooldown)) {
		t.Fatalf("limit+older probe retest_after = %v, want %v", got, t1.Add(RetestCooldown))
	}
}

// TestReadingsDB: a probe keeps whether it was a lower bound, and a playback
// sample is replaced only by a higher one, or by any once the kept sample is
// older than the reading lifetime.
func TestReadingsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, fmt.Sprintf("connection-readings-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, user) }()
	s := &Store{Pool: pool}
	const lifetime = 7 * 24 * time.Hour

	if err := s.ReportProbe(ctx, user, "device", "local", ProbeResult{Kbps: 115000, Bytes: 7187500, DurationMS: 500, Transport: "ethernet", LowerBound: true}); err != nil {
		t.Fatal(err)
	}
	if c, err := s.Connection(ctx, user, "device", "local"); err != nil || c == nil || c.Probe == nil || c.Probe.Kbps != 115000 || !c.Probe.LowerBound {
		t.Fatalf("lower-bound probe read back as %+v (%v)", c, err)
	}
	if c, err := s.Connection(ctx, user, "device", "remote:other"); err != nil || c != nil {
		t.Fatalf("another connection's row read back as %+v (%v)", c, err)
	}
	for _, step := range []struct {
		report, want int
		age          string
	}{
		{report: 30000, want: 30000},
		{report: 20000, want: 30000},
		{report: 40000, want: 40000},
		{age: "8 days", report: 10000, want: 10000},
	} {
		if step.age != "" {
			if _, err := pool.Exec(ctx, `UPDATE playback_connections SET sample_at = now() - $2::interval WHERE user_id = $1`, user, step.age); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ReportSample(ctx, user, "device", "local", step.report, lifetime); err != nil {
			t.Fatal(err)
		}
		if c, err := s.Connection(ctx, user, "device", "local"); err != nil || c == nil || c.PlaybackSample == nil || c.PlaybackSample.Kbps != step.want {
			t.Fatalf("after a %d sample (kept one aged %q): %+v (%v), want %d", step.report, step.age, c, err, step.want)
		}
	}
	rows, err := s.List(ctx, user, "device")
	if err != nil || len(rows) != 1 || rows[0].Probe == nil || !rows[0].Probe.LowerBound || rows[0].PlaybackSample == nil || rows[0].PlaybackSample.Kbps != 10000 {
		t.Fatalf("admin view: %+v (%v)", rows, err)
	}
}
