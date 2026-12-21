package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNegotiatedSessionAdvisoryLockKeyIsPinnedAndSeparatesRepresentativeInputs(t *testing.T) {
	t.Parallel()

	baseline := negotiatedSessionAdvisoryLockKey("token", "device", "route")
	const wantBaseline int64 = -2277851018424744338
	if baseline != wantBaseline {
		t.Fatalf("key = %d, want pinned value %d", baseline, wantBaseline)
	}

	testCases := []struct {
		name           string
		compatToken    string
		clientDeviceID string
		routeItemID    string
	}{
		{name: "baseline", compatToken: "token", clientDeviceID: "device", routeItemID: "route"},
		{name: "component boundary left", compatToken: "ab", clientDeviceID: "c", routeItemID: "d"},
		{name: "component boundary right", compatToken: "a", clientDeviceID: "bc", routeItemID: "d"},
		{name: "delimiter in token", compatToken: "a\x00b", clientDeviceID: "c", routeItemID: "d"},
		{name: "delimiter in device", compatToken: "a", clientDeviceID: "b\x00c", routeItemID: "d"},
		{name: "reordered components", compatToken: "device", clientDeviceID: "token", routeItemID: "route"},
		{name: "empty components", compatToken: "", clientDeviceID: "", routeItemID: ""},
		{
			name:           "long components",
			compatToken:    strings.Repeat("t", 4096),
			clientDeviceID: strings.Repeat("d", 4096),
			routeItemID:    strings.Repeat("r", 4096),
		},
	}

	seen := make(map[int64]string, len(testCases))
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			key := negotiatedSessionAdvisoryLockKey(tc.compatToken, tc.clientDeviceID, tc.routeItemID)
			if prior, exists := seen[key]; exists {
				t.Fatalf("unexpected representative collision with %q: %d", prior, key)
			}
			seen[key] = tc.name
		})
	}
}

func TestNegotiatedSessionAdvisoryLockQueriesArePinned(t *testing.T) {
	t.Parallel()

	if negotiatedSessionLegacyAdvisoryLockQuery != `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))` {
		t.Fatalf("legacy advisory lock query changed: %q", negotiatedSessionLegacyAdvisoryLockQuery)
	}
	if negotiatedSessionAdvisoryLockQuery != `SELECT pg_advisory_xact_lock($1::bigint)` {
		t.Fatalf("advisory lock query can accept text again: %q", negotiatedSessionAdvisoryLockQuery)
	}
}

type negotiatedSessionAdvisoryLockCall struct {
	query string
	args  []any
}

type negotiatedSessionAdvisoryLockRecorder struct {
	calls []negotiatedSessionAdvisoryLockCall
}

func (r *negotiatedSessionAdvisoryLockRecorder) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	r.calls = append(r.calls, negotiatedSessionAdvisoryLockCall{
		query: query,
		args:  append([]any(nil), args...),
	})
	return pgconn.CommandTag{}, nil
}

func TestAcquireNegotiatedSessionAdvisoryLockBridgesLegacyThenBigint(t *testing.T) {
	t.Parallel()

	recorder := &negotiatedSessionAdvisoryLockRecorder{}
	err := acquireNegotiatedSessionAdvisoryLock(
		context.Background(), recorder,
		"token\x00with-delimiter", "device", "route\x00item",
	)
	if err != nil {
		t.Fatalf("acquire advisory lock: %v", err)
	}
	if len(recorder.calls) != 2 {
		t.Fatalf("call count = %d, want 2", len(recorder.calls))
	}
	legacy := recorder.calls[0]
	if legacy.query != negotiatedSessionLegacyAdvisoryLockQuery {
		t.Fatalf("legacy query = %q, want %q", legacy.query, negotiatedSessionLegacyAdvisoryLockQuery)
	}
	if len(legacy.args) != 1 {
		t.Fatalf("legacy argument count = %d, want 1", len(legacy.args))
	}
	legacyScope, ok := legacy.args[0].(string)
	if !ok {
		t.Fatalf("legacy advisory lock argument type = %T, want string", legacy.args[0])
	}
	if strings.ContainsRune(legacyScope, '\x00') {
		t.Fatalf("legacy advisory lock scope contains NUL: %q", legacyScope)
	}

	versioned := recorder.calls[1]
	if versioned.query != negotiatedSessionAdvisoryLockQuery {
		t.Fatalf("versioned query = %q, want %q", versioned.query, negotiatedSessionAdvisoryLockQuery)
	}
	if len(versioned.args) != 1 {
		t.Fatalf("versioned argument count = %d, want 1", len(versioned.args))
	}
	if _, ok := versioned.args[0].(int64); !ok {
		t.Fatalf("versioned advisory lock argument type = %T, want int64", versioned.args[0])
	}
}

// Processes from before media-source ids lost their dashes lock a route that
// names a media source by its dashed id, so newer processes must take the same
// locks for its compact id.
func TestAcquireNegotiatedSessionAdvisoryLockIgnoresMediaSourceIDSpelling(t *testing.T) {
	t.Parallel()

	sourceID := EncodeNumericID(EncodedIDMediaSource, 43)
	dashed := &negotiatedSessionAdvisoryLockRecorder{}
	compact := &negotiatedSessionAdvisoryLockRecorder{}
	for recorder, routeID := range map[*negotiatedSessionAdvisoryLockRecorder]string{
		dashed:  sourceID.String(),
		compact: jellyfinGUID(sourceID),
	} {
		if err := acquireNegotiatedSessionAdvisoryLock(context.Background(), recorder, "token", "device", routeID); err != nil {
			t.Fatalf("acquire advisory lock for %q: %v", routeID, err)
		}
	}
	if fmt.Sprint(compact.calls) != fmt.Sprint(dashed.calls) {
		t.Fatalf("compact route id locks %v, dashed route id locks %v", compact.calls, dashed.calls)
	}
}

func TestMarshalPlaybackSessionStripsNestedNUL(t *testing.T) {
	wantLiteral := `literal\u0000text`
	data, err := marshalPlaybackSession(PlaybackSession{
		ClientDeviceID: "device\x00id",
		MediaSources: []PlaybackMediaSource{{
			Version: catalog.FileVersion{
				FileName:   "episode\x00name.mkv",
				EditionRaw: wantLiteral,
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal playback session: %v", err)
	}
	var got PlaybackSession
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal sanitized playback session: %v", err)
	}
	if got.ClientDeviceID != "deviceid" || got.MediaSources[0].Version.FileName != "episodename.mkv" {
		t.Fatalf("nested NUL was retained: %#v", got)
	}
	if got.MediaSources[0].Version.EditionRaw != wantLiteral {
		t.Fatalf("literal escape changed: %q", got.MediaSources[0].Version.EditionRaw)
	}
}

func TestNegotiatedPlaybackScopeIsPostgresSafeAndUnambiguous(t *testing.T) {
	left := negotiatedPlaybackScope("ab", "c\x00", "d")
	right := negotiatedPlaybackScope("a", "bc", "d")
	if strings.ContainsRune(left, '\x00') {
		t.Fatalf("scope contains PostgreSQL-invalid NUL: %q", left)
	}
	if left == right {
		t.Fatalf("scope aliases distinct field tuples: %q", left)
	}
}

func newCompatTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	var tableName *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.jellycompat_playback_sessions')::text`).Scan(&tableName); err != nil {
		t.Fatalf("check jellycompat_playback_sessions table: %v", err)
	}
	if tableName == nil || *tableName == "" {
		t.Skip("test database has not applied jellycompat playback sessions migration")
	}
	return pool
}

// newUnreachableCompatPool returns a pool whose every query fails, standing in
// for a Postgres outage without needing a database.
func newUnreachableCompatPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), "postgres://silo:silo@127.0.0.1:1/silo?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// A negotiation that fails to persist must not cost this server the cached,
// still-unstarted negotiation it would have replaced: the rolled-back write
// left that one in Postgres, and its URLs are already with the client.
func TestDurablePutNegotiatedFailureKeepsDisplacedNegotiation(t *testing.T) {
	store := NewDurableCompatPlaybackStore(newUnreachableCompatPool(t), time.Hour, nil)
	first := PlaybackSession{ID: "ps-first", CompatToken: "tok", ClientDeviceID: "dev", RouteItemID: "itm"}
	store.Put(first) // cached; the failed upsert marks it unpersisted

	second := first
	second.ID = "ps-second"
	if err := store.PutNegotiated(second); err == nil {
		t.Fatal("PutNegotiated succeeded against an unreachable database")
	}
	if _, found, err := store.Lookup(first.ID); err != nil || !found {
		t.Fatalf("displaced negotiation: found=%v err=%v, want it served from cache", found, err)
	}
	if !store.isUnpersisted(first.ID) {
		t.Fatal("displaced negotiation lost its unpersisted mark")
	}
	if _, found, _ := store.Lookup(second.ID); found {
		t.Fatal("unpersisted negotiation is still cached")
	}
}

// A route that names a media source was stored with its dashed id before
// #4491. After the upgrade, the same negotiation on another replica must still
// replace that row rather than leave a second unstarted negotiation beside it.
func TestDurablePutNegotiatedReplacesRowStoredWithDashedRouteID(t *testing.T) {
	pool := newCompatTestPool(t)
	sourceID := EncodeNumericID(EncodedIDMediaSource, 43)
	negotiation := func(id, sourceSpelling string) PlaybackSession {
		session := PlaybackSession{
			ID:             id,
			CompatToken:    t.Name(),
			ClientDeviceID: "device",
			RouteItemID:    sourceSpelling,
			MediaSources:   []PlaybackMediaSource{{ID: sourceSpelling}},
		}
		session.NegotiationVariant = compatNegotiationVariant(session.MediaSources)
		return session
	}
	legacy := negotiation(t.Name()+"-legacy", sourceID.String())
	upgraded := negotiation(t.Name()+"-upgraded", jellyfinGUID(sourceID))
	before := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	after := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	t.Cleanup(func() {
		before.Delete(legacy.ID)
		after.Delete(upgraded.ID)
	})

	if err := before.PutNegotiated(legacy); err != nil {
		t.Fatalf("store legacy negotiation: %v", err)
	}
	if err := after.PutNegotiated(upgraded); err != nil {
		t.Fatalf("store upgraded negotiation: %v", err)
	}
	if _, found, err := after.load(legacy.ID); err != nil || found {
		t.Fatalf("legacy negotiation row: found=%v err=%v, want it replaced", found, err)
	}
}

func TestPlaybackSessionStoreTerminalClaimIsAtomicAndOwnerScoped(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "owner", UpstreamSessionID: "upstream-1"})
	event := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1"}

	if _, err := store.StageTerminal("play-1", "other", event, true); err == nil {
		t.Fatal("foreign token staged terminal event")
	}
	if _, err := store.StageTerminal("play-1", "owner", event, true); err != nil {
		t.Fatal("owner failed to stage terminal event")
	}
	claimUntil := time.Now().Add(time.Minute)
	if _, err := store.ClaimTerminal("play-1", "other", claimUntil); err == nil {
		t.Fatal("foreign token claimed terminal event")
	}
	got, err := store.ClaimTerminal("play-1", "owner", claimUntil)
	if err != nil || got.UpstreamSessionID != "upstream-1" {
		t.Fatalf("owner claim failed: err=%v session=%+v", err, got)
	}
	if _, err := store.ClaimTerminal("play-1", "owner", claimUntil.Add(time.Minute)); err == nil {
		t.Fatal("terminal event was claimed twice")
	}
}

// TestPlaybackSessionStoreRetireChecksUpstreamUnderLock: an end looks a play
// up by its upstream session and then retires it. A method or upstream
// switch that lands between the two must leave the play it attached alone,
// so the retiring step checks the play again under the lock it marks it in.
func TestPlaybackSessionStoreRetireChecksUpstreamUnderLock(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "moved", CompatToken: "token", UpstreamSessionID: "new", UpstreamPlayMethod: "transcode"})
	store.Put(PlaybackSession{ID: "direct", CompatToken: "token", UpstreamSessionID: "old", UpstreamPlayMethod: "direct"})
	store.Put(PlaybackSession{ID: "current", CompatToken: "token", UpstreamSessionID: "old", UpstreamPlayMethod: "remux"})
	for id, want := range map[string]bool{"moved": false, "direct": false, "current": true} {
		if got := store.retireIfOnUpstream(id, "old"); got != want {
			t.Errorf("retire %s for the old upstream session = %v, want %v", id, got, want)
		}
		if _, routable := store.Get(id); routable == want {
			t.Errorf("%s routable = %v after the end", id, routable)
		}
	}
}

func TestPlaybackSessionStoreDeactivateRetainsOnlyFinalReportLookup(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:                  "play-1",
		CompatToken:         "owner",
		ClientPlaySessionID: "client-play-1",
		UpstreamSessionID:   "upstream-1",
	})

	event := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1"}
	terminal, err := store.StageTerminal("play-1", "owner", event, true)
	if err != nil || !terminal.Terminal {
		t.Fatalf("terminal stage failed: err=%v session=%+v", err, terminal)
	}
	if _, ok := store.Get("play-1"); ok {
		t.Fatal("terminal session remained available to ordinary lookup")
	}
	if _, ok := store.FindByClientPlaySessionID("owner", "client-play-1"); ok {
		t.Fatal("terminal session remained available to ordinary alias lookup")
	}
	if _, ok := store.GetFinalizable("play-1", "owner"); !ok {
		t.Fatal("terminal session was unavailable to final report lookup")
	}
	if _, ok := store.FindFinalizableByClientPlaySessionID("owner", "client-play-1", "", ""); !ok {
		t.Fatal("terminal session was unavailable to final alias lookup")
	}
	claimUntil := time.Now().Add(time.Minute)
	claimed, err := store.ClaimTerminal("play-1", "owner", claimUntil)
	if err != nil || !claimed.Terminal {
		t.Fatalf("final report could not claim terminal session: err=%v session=%+v", err, claimed)
	}
	store.CompleteTerminal("play-1", "owner", claimUntil, claimed.TerminalClaimVersion)
	if _, ok := store.GetFinalizable("play-1", "owner"); ok {
		t.Fatal("authoritatively completed terminal session was retained")
	}
}

func TestPlaybackSessionStoreFinalAliasLookupDisambiguatesReusedAlias(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:                  "old-play",
		CompatToken:         "owner",
		ClientPlaySessionID: "reused-client-play",
		RouteItemID:         "old-item",
		MediaSources:        []PlaybackMediaSource{{ID: "old-source"}},
		UpstreamSessionID:   "old-upstream",
	})
	if _, err := store.StageTerminal(
		"old-play",
		"owner",
		watchsync.ScrobbleEvent{PlaybackSessionID: "old-upstream"},
		false,
	); err != nil {
		t.Fatalf("stage old terminal play: %v", err)
	}
	store.Put(PlaybackSession{
		ID:                  "current-play",
		CompatToken:         "owner",
		ClientPlaySessionID: "reused-client-play",
		RouteItemID:         "current-item",
		MediaSources:        []PlaybackMediaSource{{ID: "current-source"}},
		UpstreamSessionID:   "current-upstream",
	})

	if _, ok := store.FindFinalizableByClientPlaySessionID(
		"owner", "reused-client-play", "", "",
	); ok {
		t.Fatal("unscoped reused alias unexpectedly selected an arbitrary play")
	}
	current, ok := store.FindFinalizableByClientPlaySessionID(
		"owner", "reused-client-play", "current-item", "current-source",
	)
	if !ok || current.ID != "current-play" {
		t.Fatalf("current report resolved to ok=%v session=%+v", ok, current)
	}
	old, ok := store.FindFinalizableByClientPlaySessionID(
		"owner", "reused-client-play", "old-item", "old-source",
	)
	if !ok || old.ID != "old-play" {
		t.Fatalf("late old report resolved to ok=%v session=%+v", ok, old)
	}
	oldByRoute, _, ok := store.FindFinalizableByRoute("owner", "old-source")
	if !ok || oldByRoute.ID != "old-play" {
		t.Fatalf("terminal route resolved to ok=%v session=%+v", ok, oldByRoute)
	}
}

func TestPlaybackSessionStoreExpiredTerminalLeaseCanBeReclaimed(t *testing.T) {
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	store := NewPlaybackSessionStore(time.Hour, func() time.Time { return now })
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "owner"})
	event := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1"}
	if _, err := store.StageTerminal("play-1", "owner", event, true); err != nil {
		t.Fatalf("stage terminal: %v", err)
	}
	firstLease := now.Add(10 * time.Second)
	firstClaim, err := store.ClaimTerminal("play-1", "owner", firstLease)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	now = firstLease.Add(time.Microsecond)
	secondLease := now.Add(10 * time.Second)
	secondClaim, err := store.ClaimTerminal("play-1", "owner", secondLease)
	if err != nil {
		t.Fatalf("reclaim expired lease: %v", err)
	}
	store.CompleteTerminal("play-1", "owner", firstLease, firstClaim.TerminalClaimVersion)
	if _, ok := store.GetFinalizable("play-1", "owner"); !ok {
		t.Fatal("stale first lease completed the successor's terminal row")
	}
	store.CompleteTerminal("play-1", "owner", secondLease, secondClaim.TerminalClaimVersion)
	if _, ok := store.GetFinalizable("play-1", "owner"); ok {
		t.Fatal("successor lease did not complete terminal row")
	}
}

func TestPlaybackSessionStorePendingScanEvictsExpiredTerminal(t *testing.T) {
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	store := NewPlaybackSessionStore(time.Minute, func() time.Time { return now })
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "owner"})
	if _, err := store.StageTerminal(
		"play-1", "owner", watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1"}, false,
	); err != nil {
		t.Fatalf("stage terminal: %v", err)
	}
	now = now.Add(2 * time.Minute)
	pending, err := store.ListPendingTerminals(context.Background(), 100)
	if err != nil {
		t.Fatalf("list pending terminals: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expired pending terminals = %d, want 0", len(pending))
	}
	store.mu.RLock()
	remaining := len(store.sessions)
	store.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expired terminal entries retained in memory = %d", remaining)
	}
}

func TestDurableCompatPlaybackStoreExpiryClearsFailureBookkeeping(t *testing.T) {
	now := time.Date(2026, 7, 22, 12, 0, 0, 0, time.UTC)
	store := NewDurableCompatPlaybackStore(nil, time.Minute, func() time.Time { return now })
	store.mem.Put(PlaybackSession{ID: "play-1", CompatToken: "owner"})
	store.markUnpersisted("play-1")
	store.appendPendingUpdate("play-1", "owner", func(*PlaybackSession) error { return nil })
	now = now.Add(2 * time.Minute)

	if _, err := store.DeleteExpired(context.Background()); err != nil {
		t.Fatalf("delete expired: %v", err)
	}
	if store.isUnpersisted("play-1") {
		t.Fatal("expired session retained its unpersisted marker")
	}
	if store.hasPendingUpdates("play-1") {
		t.Fatal("expired session retained pending update closures")
	}
}

func TestDurableCompatPlaybackStoreBoundsGenerationTombstones(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	before := store.idGenerationSnapshot("old-session")
	for i := 0; i <= compatValidationCacheLimit; i++ {
		store.bumpCacheGenerations(fmt.Sprintf("missing-%d", i), "")
	}
	store.generationMu.Lock()
	count := len(store.idGenerations)
	epoch := store.generationEpoch
	store.generationMu.Unlock()
	if count > compatValidationCacheLimit {
		t.Fatalf("generation tombstones = %d, limit = %d", count, compatValidationCacheLimit)
	}
	if epoch == 0 || before == store.idGenerationSnapshot("old-session") {
		t.Fatal("generation eviction did not invalidate an older captured stamp")
	}
}

func TestPlaybackSessionStoreNewAuthoritativeEventSurvivesStaleCompletion(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play-1", CompatToken: "owner"})
	firstEvent := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1", PositionSeconds: 45}
	if _, err := store.StageTerminal("play-1", "owner", firstEvent, true); err != nil {
		t.Fatalf("stage first event: %v", err)
	}
	firstLease := time.Now().Add(time.Minute)
	firstClaim, err := store.ClaimTerminal("play-1", "owner", firstLease)
	if err != nil {
		t.Fatalf("claim first event: %v", err)
	}
	secondEvent := watchsync.ScrobbleEvent{PlaybackSessionID: "upstream-1", PositionSeconds: 90}
	if _, err := store.StageTerminal("play-1", "owner", secondEvent, true); err != nil {
		t.Fatalf("stage replacement event: %v", err)
	}

	store.CompleteTerminal("play-1", "owner", firstLease, firstClaim.TerminalClaimVersion)
	store.ReleaseTerminalClaim("play-1", "owner", firstLease, firstClaim.TerminalClaimVersion, false)
	pending, ok := store.GetFinalizable("play-1", "owner")
	if !ok || pending.TerminalScrobbleEvent == nil || pending.TerminalScrobbleEvent.PositionSeconds != 90 {
		t.Fatalf("replacement event was lost: ok=%v session=%+v", ok, pending)
	}
	secondLease := firstLease.Add(time.Minute)
	secondClaim, err := store.ClaimTerminal("play-1", "owner", secondLease)
	if err != nil {
		t.Fatalf("claim replacement event: %v", err)
	}
	store.CompleteTerminal("play-1", "owner", secondLease, secondClaim.TerminalClaimVersion)
	if _, ok := store.GetFinalizable("play-1", "owner"); ok {
		t.Fatal("replacement event was not completed")
	}
}

func TestDurableCompatPlaybackStoreDiscardsTokenSnapshotAfterLocalMutation(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	generation := store.tokenGenerationSnapshot("owner")
	store.cacheMutationMu.Lock()
	store.mem.Put(PlaybackSession{ID: "new-session", CompatToken: "owner", RouteItemID: "route-1"})
	store.bumpCacheGenerations("new-session", "owner")
	store.cacheMutationMu.Unlock()

	if store.applyCompatTokenSnapshot("owner", nil, generation) {
		t.Fatal("stale token snapshot applied after a concurrent local mutation")
	}
	if _, _, ok := store.mem.FindByRoute("owner", "route-1"); !ok {
		t.Fatal("stale token snapshot deleted the concurrent local session")
	}
}

func TestDurableCompatPlaybackStoreAppliesTokenSnapshotAfterUnrelatedMutation(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	store.mem.Put(PlaybackSession{ID: "stale-session", CompatToken: "owner", RouteItemID: "route-1"})
	generation := store.tokenGenerationSnapshot("owner")
	store.cacheMutationMu.Lock()
	store.mem.Put(PlaybackSession{ID: "other-session", CompatToken: "other"})
	store.bumpCacheGenerations("other-session", "other")
	store.cacheMutationMu.Unlock()

	if !store.applyCompatTokenSnapshot("owner", nil, generation) {
		t.Fatal("unrelated local mutation incorrectly invalidated the token snapshot")
	}
	if _, _, ok := store.mem.FindByRoute("owner", "route-1"); ok {
		t.Fatal("valid token snapshot was not applied after unrelated mutation")
	}
}

func TestDurableCompatPlaybackStoreDoesNotReviveLocalTerminalFromActiveSnapshot(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	active := PlaybackSession{ID: "play-1", CompatToken: "owner", RouteItemID: "route-1"}
	store.mem.Put(active)
	if err := store.mem.HideFromRouting("play-1", "owner"); err != nil {
		t.Fatalf("hide local terminal: %v", err)
	}
	generation := store.tokenGenerationSnapshot("owner")

	if !store.applyCompatTokenSnapshot("owner", []PlaybackSession{active}, generation) {
		t.Fatal("active durable snapshot was unexpectedly discarded")
	}
	if _, ok := store.mem.Get("play-1"); ok {
		t.Fatal("active durable snapshot revived a locally terminal session")
	}
	if terminal, ok := store.mem.GetFinalizable("play-1", "owner"); !ok || !terminal.Terminal {
		t.Fatalf("local terminal marker was lost: ok=%v session=%+v", ok, terminal)
	}
}

func TestDurableCompatPlaybackStorePreservesPendingUpdateFromOlderSnapshot(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	local := PlaybackSession{ID: "play-1", CompatToken: "owner", UpstreamSessionID: "upstream-new"}
	store.mem.Put(local)
	store.appendPendingUpdate("play-1", "owner", func(session *PlaybackSession) error {
		session.UpstreamSessionID = "upstream-new"
		return nil
	})
	generation := store.tokenGenerationSnapshot("owner")
	durable := local
	durable.UpstreamSessionID = "upstream-old"

	if !store.applyCompatTokenSnapshot("owner", []PlaybackSession{durable}, generation) {
		t.Fatal("durable snapshot was unexpectedly discarded")
	}
	if got, ok := store.mem.Get("play-1"); !ok || got.UpstreamSessionID != "upstream-new" {
		t.Fatalf("pending local update was overwritten: ok=%v session=%+v", ok, got)
	}
}

func TestDurableCompatPlaybackStoreDropsPendingSessionMissingFromSnapshot(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	store.mem.Put(PlaybackSession{ID: "play-1", CompatToken: "owner", RouteItemID: "route-1"})
	store.appendPendingUpdate("play-1", "owner", func(session *PlaybackSession) error {
		session.UpstreamSessionID = "upstream-new"
		return nil
	})
	generation := store.tokenGenerationSnapshot("owner")

	if !store.applyCompatTokenSnapshot("owner", nil, generation) {
		t.Fatal("durable deletion snapshot was unexpectedly discarded")
	}
	if _, _, ok := store.mem.FindByRoute("owner", "route-1"); ok {
		t.Fatal("missing durable row remained routable due to a pending update")
	}
	if store.hasPendingUpdates("play-1") {
		t.Fatal("pending update survived authoritative durable deletion")
	}
}

func TestDurableCompatPlaybackStoreTokenSnapshotKeepsOtherTokenPendingUpdates(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	store.mem.Put(PlaybackSession{ID: "play-a", CompatToken: "owner-a"})
	store.mem.Put(PlaybackSession{ID: "play-b", CompatToken: "owner-b"})
	store.appendPendingUpdate("play-b", "owner-b", func(session *PlaybackSession) error {
		session.UpstreamSessionID = "upstream-b"
		return nil
	})
	generation := store.tokenGenerationSnapshot("owner-a")

	if !store.applyCompatTokenSnapshot(
		"owner-a", []PlaybackSession{{ID: "play-a", CompatToken: "owner-a"}}, generation,
	) {
		t.Fatal("token A snapshot was unexpectedly discarded")
	}
	if !store.hasPendingUpdates("play-b") {
		t.Fatal("token A snapshot discarded token B's pending update")
	}
}

func TestDurableCompatPlaybackStoreSerializesSameSessionMutations(t *testing.T) {
	store := NewDurableCompatPlaybackStore(nil, time.Hour, nil)
	unlock := store.lockSessionMutation("play-1")
	acquired := make(chan struct{})
	released := make(chan struct{})
	go func() {
		secondUnlock := store.lockSessionMutation("play-1")
		close(acquired)
		<-released
		secondUnlock()
	}()
	select {
	case <-acquired:
		t.Fatal("same-session mutation lock was acquired concurrently")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
		close(released)
	case <-time.After(time.Second):
		t.Fatal("same-session mutation did not resume after release")
	}
}

// TestDurableCompatPlaybackStoreUpdateRejectionAcrossReplicas: two API
// replicas whose caches both hold the same upstream session race the
// compare-and-swap ensureUpstreamPlayback uses to attach a new one. The row
// lock serializes them, so the second must see the first's commit, get
// errUpstreamReplaced, and leave its cache matching the committed row rather
// than keeping a second upstream session of its own.
func TestDurableCompatPlaybackStoreUpdateRejectionAcrossReplicas(t *testing.T) {
	pool := newCompatTestPool(t)
	replicas := []*DurableCompatPlaybackStore{
		NewDurableCompatPlaybackStore(pool, time.Hour, nil),
		NewDurableCompatPlaybackStore(pool, time.Hour, nil),
	}
	id := t.Name()
	replicas[0].Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: "up-0"})
	t.Cleanup(func() { replicas[0].Delete(id) })
	for _, replica := range replicas {
		if got, ok := replica.Get(id); !ok || got.UpstreamSessionID != "up-0" {
			t.Fatalf("warm cache = %+v, %v", got, ok)
		}
	}

	errs := make([]error, len(replicas))
	start := make(chan struct{})
	done := make(chan int)
	for i, replica := range replicas {
		go func() {
			<-start
			errs[i] = replica.Update(id, func(current *PlaybackSession) error {
				if current.UpstreamSessionID != "up-0" {
					return errUpstreamReplaced
				}
				current.UpstreamSessionID = fmt.Sprintf("up-%c", 'A'+i)
				return nil
			})
			done <- i
		}()
	}
	close(start)
	<-done
	<-done

	row, ok, err := replicas[0].load(id)
	if err != nil || !ok {
		t.Fatalf("load row: %v, %v", ok, err)
	}
	winners := 0
	for i, replica := range replicas {
		switch {
		case errs[i] == nil:
			winners++
		case !errors.Is(errs[i], errUpstreamReplaced):
			t.Fatalf("replica %d Update err = %v, want nil or errUpstreamReplaced", i, errs[i])
		}
		cached, ok := replica.mem.Get(id)
		if !ok {
			t.Fatalf("replica %d dropped the session from its cache", i)
		}
		if cached.UpstreamSessionID != row.UpstreamSessionID {
			t.Errorf("replica %d cache upstream = %q, row upstream = %q", i, cached.UpstreamSessionID, row.UpstreamSessionID)
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d (errs %v), want exactly one", winners, errs)
	}
}

// TestDurableCompatPlaybackStoreRetiresUpstreamSessionAcrossReplicas: an
// administrator's end can land on a replica that never served the play. The
// retirement must stop the replica that does serve it from routing the play:
// at once on the replica that retired it, and on the other once its cached
// copy is revalidated. A direct play is retired from neither.
func TestDurableCompatPlaybackStoreRetiresUpstreamSessionAcrossReplicas(t *testing.T) {
	pool := newCompatTestPool(t)
	now := time.Now()
	clock := func() time.Time { return now }
	holder := NewDurableCompatPlaybackStore(pool, time.Hour, clock)
	other := NewDurableCompatPlaybackStore(pool, time.Hour, clock)
	id := t.Name()
	for upstream, method := range map[string]string{"up-remote": "transcode", "up-repeat": "transcode", "up-local": "remux", "up-direct": "direct"} {
		holder.Put(PlaybackSession{ID: id + upstream, CompatToken: id, UpstreamSessionID: id + upstream, UpstreamPlayMethod: method})
		t.Cleanup(func() { holder.Delete(id + upstream) })
		if _, ok := holder.Get(id + upstream); !ok {
			t.Fatalf("holder does not route %s", upstream)
		}
	}

	for name, replica := range map[string]*DurableCompatPlaybackStore{"holder": holder, "other": other} {
		if retired, err := replica.RetireUpstreamSession(id + "up-direct"); err != nil || retired {
			t.Fatalf("retire a direct play from the %s = %v, %v, want it left alone", name, retired, err)
		}
	}

	if retired, err := other.RetireUpstreamSession(id + "up-remote"); err != nil || !retired {
		t.Fatalf("retire from the replica without the play = %v, %v", retired, err)
	}
	if retired, err := holder.RetireUpstreamSession(id + "up-local"); err != nil || !retired {
		t.Fatalf("retire from the replica holding the play = %v, %v", retired, err)
	}
	if _, ok := holder.Get(id + "up-local"); ok {
		t.Fatal("the replica that retired its own play still routes it")
	}
	// A repeat on the holder finds nothing left to retire, and stops the
	// holder routing its cached copy without waiting for a revalidation.
	if retired, err := other.RetireUpstreamSession(id + "up-repeat"); err != nil || !retired {
		t.Fatalf("retire before the repeat = %v, %v", retired, err)
	}
	if retired, err := holder.RetireUpstreamSession(id + "up-repeat"); err != nil || retired {
		t.Fatalf("repeat retire = %v, %v, want nothing left to retire", retired, err)
	}
	if _, ok := holder.Get(id + "up-repeat"); ok {
		t.Fatal("the holder still routes its cached copy after a repeat end")
	}
	now = now.Add(compatCacheRevalidationInterval)
	if _, ok := holder.Get(id + "up-remote"); ok {
		t.Fatal("the holder still routes a play another replica retired")
	}
	if _, ok := holder.Get(id + "up-direct"); !ok {
		t.Fatal("the holder no longer routes the direct play")
	}
}

// A play offered because its playback stalled is judged by the progress every
// server saves on its lifecycle row, so a client repeating a paused position no
// longer keeps it and one server's stale copy cannot end a play another is
// progressing. A contact candidate may have an old grant timestamp while
// another server accepts progress reports for an already buffered stream.
func TestClaimNativeSessionExpiryJudgesStalledPlaysByProgressPostgres(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := context.Background()
	const limit = playback.NoProgressSessionGrace + playback.SharedProgressMargin
	now := time.Now()
	clock := now
	store := NewDurableCompatPlaybackStore(pool, time.Hour, func() time.Time { return clock })
	var account int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, t.Name()+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) })
	owner := PseudoUserID(account, "profile").String()
	cases := []struct {
		name                   string
		contactAge             time.Duration
		progressAge, resumeAge time.Duration // zero progressAge: none saved
		state                  string        // empty: no lifecycle row
		byProgress, want       bool
	}{
		{"stale progress, fresh contact", 0, limit + time.Minute, 2 * time.Hour, "playing", true, true},
		{"stale progress, paused", 0, limit + time.Minute, time.Minute, "paused", true, true},
		{"stale progress, just resumed", 0, limit + time.Minute, time.Minute, "playing", true, true},
		{"progress within the margin", 0, limit - time.Second*30, 2 * time.Hour, "playing", true, false},
		{"progress 22 minutes ago", 0, 22 * time.Minute, 2 * time.Hour, "playing", true, false},
		{"unknown progress", 10 * time.Minute, 0, 2 * time.Hour, "playing", true, false},
		{"no lifecycle row", 10 * time.Minute, 0, 0, "", true, false},
		{"contact candidate, fresh contact", 0, limit + time.Minute, 2 * time.Hour, "playing", false, false},
		{"contact candidate, recent progress elsewhere", time.Minute, time.Second, 2 * time.Minute, "playing", false, false},
		{"contact candidate, progress within save margin", 2 * time.Minute, 50 * time.Second, 2 * time.Minute, "playing", false, false},
		{"contact candidate, progress older than margin", 3 * time.Minute, 2 * time.Minute, 2 * time.Minute, "playing", false, true},
		{"contact candidate, just resumed elsewhere", 4 * time.Minute, 4 * time.Minute, time.Second, "playing", false, false},
		{"contact candidate, recent pause elsewhere", 3 * time.Minute, 3 * time.Minute, 2 * time.Minute, "paused", false, false},
		{"contact candidate, abandoned pause", 40 * time.Minute, 40 * time.Minute, 40 * time.Minute, "paused", false, true},
		{"contact candidate, unknown progress", 2 * time.Minute, 0, 2 * time.Minute, "playing", false, true},
		{"contact candidate, stopped", time.Minute, time.Second, time.Second, "stopped", false, true},
		{"contact candidate, no lifecycle row", time.Minute, 0, 0, "", false, true},
	}
	candidates := make([]playback.SessionExpiryCandidate, 0, len(cases)+1)
	for _, c := range cases {
		id := uuid.NewString()
		play := PlaybackSession{ID: id, CompatToken: t.Name(), UserID: owner, UpstreamSessionID: id, UpstreamPlayMethod: "transcode"}
		clock = now.Add(-c.contactAge)
		store.Put(play)
		clock = now
		t.Cleanup(func() { store.Delete(id) })
		if c.state != "" {
			if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
				(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, activity_at, end_reason)
				VALUES ($1, 'jellyfin', $2, nextval('playback_session_lifecycle_seq'), $3, 'profile', 1, 1, NOW() - interval '3 hours',
					NOW() - make_interval(secs => $4), CASE WHEN $5::float8 > 0 THEN NOW() - make_interval(secs => $5) END,
					CASE WHEN $2='stopped' THEN 'stopped' END)`,
				id, c.state, account, c.resumeAge.Seconds(), c.progressAge.Seconds()); err != nil {
				t.Fatal(err)
			}
		}
		candidates = append(candidates, playback.SessionExpiryCandidate{
			Session:        playback.Session{ID: id, UserID: account, ProfileID: "profile"},
			InactiveBefore: now.Add(-playback.DefaultActiveSessionGrace),
			ByProgress:     c.byProgress,
		})
	}
	claimed, err := store.ClaimNativeSessionExpiry(ctx, append(candidates, playback.SessionExpiryCandidate{
		Session: playback.Session{ID: "not-a-uuid", UserID: account, ProfileID: "profile"}, ByProgress: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		if claimed[candidates[i].ID] != c.want {
			t.Errorf("%s: claimed = %v, want %v", c.name, claimed[candidates[i].ID], c.want)
		}
	}
}

// stalledCompatPlay is a Jellyfin play that made progress two hours ago, and
// the candidate a server offers it as.
func stalledCompatPlay(t *testing.T, pool *pgxpool.Pool, store *DurableCompatPlaybackStore) playback.SessionExpiryCandidate {
	t.Helper()
	ctx := t.Context()
	var account int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, t.Name()+uuid.NewString()).Scan(&account); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, account) })
	id := uuid.NewString()
	store.Put(PlaybackSession{ID: id, CompatToken: t.Name(), UserID: PseudoUserID(account, "profile").String(), UpstreamSessionID: id, UpstreamPlayMethod: "transcode"})
	t.Cleanup(func() { store.Delete(id) })
	if _, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
		(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, activity_at)
		VALUES ($1, 'jellyfin', 'paused', nextval('playback_session_lifecycle_seq'), $2, 'profile', 1, 1,
			NOW() - interval '3 hours', NOW() - interval '2 hours', NOW() - interval '2 hours')`, id, account); err != nil {
		t.Fatal(err)
	}
	return playback.SessionExpiryCandidate{Session: playback.Session{ID: id, UserID: account, ProfileID: "profile"}, ByProgress: true}
}

// TestStalledClaimSkipsALockedProgressRowPostgres pins that a play whose
// progress row another writer holds is refused without waiting, so the claim's
// short deadline does not refuse the rest of the batch with it.
func TestStalledClaimSkipsALockedProgressRowPostgres(t *testing.T) {
	pool := newCompatTestPool(t)
	store := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	busy, idle := stalledCompatPlay(t, pool, store), stalledCompatPlay(t, pool, store)
	holder, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(t.Context(), `UPDATE playback_session_lifecycle SET watch='{}' WHERE session_id=$1`, busy.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	claimed, err := store.ClaimNativeSessionExpiry(ctx, []playback.SessionExpiryCandidate{busy, idle})
	if err != nil || claimed[busy.ID] || !claimed[idle.ID] {
		t.Fatalf("claimed = %v, %v; want only %s", claimed, err, idle.ID)
	}
	busy.ByProgress = false
	busy.InactiveBefore = time.Now()
	claimed, err = store.ClaimNativeSessionExpiry(ctx, []playback.SessionExpiryCandidate{busy})
	if err != nil || claimed[busy.ID] {
		t.Fatalf("idle claim with locked progress = %v, %v; want no claim", claimed, err)
	}
}

// TestStalledClaimSeesMediaItWaitedForPostgres pins that the claim judges a
// stalled play's progress after it has the play's row lock. Media saved while
// it waited keeps the play.
func TestStalledClaimSeesMediaItWaitedForPostgres(t *testing.T) {
	pool := newCompatTestPool(t)
	ctx := t.Context()
	store := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	candidate := stalledCompatPlay(t, pool, store)
	id := candidate.ID
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid() FROM jellycompat_playback_sessions WHERE id=$1 FOR UPDATE`, id).Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		claimed map[string]bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		claimed, err := store.ClaimNativeSessionExpiry(ctx, []playback.SessionExpiryCandidate{candidate})
		done <- result{claimed, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for waiting := false; !waiting; {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if !waiting && time.Now().After(deadline) {
			t.Fatal("the claim never waited for the play's row")
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE playback_session_lifecycle SET activity_at=NOW() WHERE session_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || got.claimed[id] {
		t.Fatalf("claimed = %v, %v; want the play with new media kept", got.claimed, got.err)
	}
}

type afterPlaybackRead func()

func (afterPlaybackRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (after afterPlaybackRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	after()
}

// TestDurableCompatPlaybackStoreRetireLeavesMovedPlay: a replica whose cached
// copy still names an upstream session, and still owes the row an unrelated
// write, must not retire the play from that copy once another replica has
// moved it to a new upstream session. The row decides: it stays routable, the
// owed write still lands, and the replica adopts the row's state. The owed
// write is queued the way a failed Update queues it, which a live pool cannot
// be made to do.
func TestDurableCompatPlaybackStoreRetireLeavesMovedPlay(t *testing.T) {
	pool := newCompatTestPool(t)
	stale := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	mover := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	for _, method := range []string{"direct", "transcode"} {
		t.Run("moved to "+method, func(t *testing.T) {
			id := t.Name()
			oldUpstream, newUpstream := id+"-old", id+"-new"
			stale.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: oldUpstream, UpstreamPlayMethod: "transcode"})
			t.Cleanup(func() { stale.Delete(id) })
			owed := func(session *PlaybackSession) error {
				session.ProgressPersistenceKnown = true
				return nil
			}
			if err := stale.mem.Update(id, owed); err != nil {
				t.Fatal(err)
			}
			stale.appendPendingUpdate(id, id, owed)
			if err := mover.Update(id, func(session *PlaybackSession) error {
				session.UpstreamSessionID, session.UpstreamPlayMethod = newUpstream, method
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			if retired, err := stale.RetireUpstreamSession(oldUpstream); err != nil || retired {
				t.Fatalf("retire the replaced upstream session = %v, %v, want nothing retired", retired, err)
			}
			row, ok, err := mover.load(id)
			if err != nil || !ok || row.Terminal || row.UpstreamSessionID != newUpstream || !row.ProgressPersistenceKnown {
				t.Fatalf("row = %+v, %v, %v; want the moved play routable with the owed write applied", row, ok, err)
			}
			if got, ok := stale.Get(id); !ok || got.UpstreamSessionID != newUpstream || got.UpstreamPlayMethod != method {
				t.Fatalf("stale replica reads %+v, %v; want the row's new upstream session", got, ok)
			}
		})
	}

	t.Run("retired grant still accepts the owner final report offline", func(t *testing.T) {
		id, old := t.Name(), uuid.NewString()
		session := playback.Session{ID: old, UserID: 1, ProfileID: "profile", IsJellyfinCompat: true}
		stale.Put(PlaybackSession{ID: id, CompatToken: id, UserID: PseudoUserID(session.UserID, session.ProfileID).String(),
			UpstreamSessionID: old, UpstreamPlayMethod: "direct"})
		t.Cleanup(func() { stale.Delete(id) })
		// Negotiations hold this read lock during database I/O. The
		// claim runs under the session manager lock and cannot wait for one.
		stale.cacheMutationMu.RLock()
		done := make(chan error, 1)
		go func() {
			claimed, err := stale.ClaimNativeSessionExpiry(t.Context(), []playback.SessionExpiryCandidate{{Session: session, InactiveBefore: time.Now()}})
			if err == nil && !claimed[old] {
				err = errors.New("retirement refused")
			}
			done <- err
		}()
		select {
		case err := <-done:
			stale.cacheMutationMu.RUnlock()
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			stale.cacheMutationMu.RUnlock()
			<-done
			t.Fatal("claim waited for an unrelated negotiation")
		}
		stale.ExpireUpstreamSession(old)
		stale.pool = newUnreachableCompatPool(t)
		defer func() { stale.pool = pool }()
		if _, ok := stale.Get(id); ok {
			t.Fatal("retired play still routes")
		}
		if _, ok := stale.GetFinalizable(id, "other"); ok {
			t.Fatal("wrong owner can finalize")
		}
		if play, ok := stale.GetFinalizable(id, id); !ok || !play.Terminal || play.UpstreamSessionID != old {
			t.Fatal("lost the retired play during a database outage")
		}
	})

	t.Run("expiry hook after direct play moved", func(t *testing.T) {
		id, old, next := t.Name(), uuid.NewString(), uuid.NewString()
		session := playback.Session{ID: old, UserID: 1, ProfileID: "profile", IsJellyfinCompat: true}
		stale.Put(PlaybackSession{ID: id, CompatToken: id, UserID: PseudoUserID(session.UserID, session.ProfileID).String(),
			StaticSourceID: "source"})
		t.Cleanup(func() { stale.Delete(id) })
		// The initial insert committed but the reply was lost. The later
		// successful attach proves the grant exists on both replicas.
		stale.markUnpersisted(id)
		if err := stale.Update(id, func(play *PlaybackSession) error {
			play.UpstreamSessionID, play.UpstreamPlayMethod = old, "direct"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := mover.Update(id, func(play *PlaybackSession) error {
			play.UpstreamSessionID = next
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		claimed, err := stale.ClaimNativeSessionExpiry(t.Context(), []playback.SessionExpiryCandidate{{Session: session, InactiveBefore: time.Now()}})
		if err != nil || !claimed[old] {
			t.Fatalf("old session should expire locally: %v, %v", claimed, err)
		}
		handler := PlaybackHandler{playbackStore: stale}
		// The claim succeeded, but Postgres is unreachable during the hook.
		stale.pool = newUnreachableCompatPool(t)
		handler.handleExpiredSession(&session)
		stale.pool = pool
		if row, ok, err := mover.load(id); err != nil || !ok || row.Terminal || row.UpstreamSessionID != next {
			t.Fatal("expiry hook retired the moved play")
		}
		if play, ok := stale.Get(id); !ok || play.UpstreamSessionID != next {
			t.Fatal("expired replica did not adopt the new binding")
		}
	})

	for _, path := range []string{"lookup", "finalizable", "alias", "lookup old snapshot", "finalizable old snapshot"} {
		t.Run(path+" during expiry of the old binding", func(t *testing.T) {
			id, old, next := t.Name(), uuid.NewString(), uuid.NewString()
			play := PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: old, UpstreamPlayMethod: "direct", RouteItemID: "movie"}
			if path == "alias" {
				play.ClientPlaySessionID = "client"
			}
			stale.Put(play)
			t.Cleanup(func() { stale.Delete(id) })
			move := func() {
				if err := mover.Update(id, func(play *PlaybackSession) error {
					play.UpstreamSessionID = next
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			cfg := pool.Config()
			if strings.HasSuffix(path, "old snapshot") {
				// The query already read the old binding when the move committed.
				cfg.ConnConfig.Tracer = afterPlaybackRead(sync.OnceFunc(func() {
					move()
					stale.ExpireUpstreamSession(old)
				}))
			} else {
				move()
				// The query will see the new binding after the eviction.
				cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
					stale.ExpireUpstreamSession(old)
					return true, nil
				}
			}
			reader, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			stale.invalidateValidation(id, id)
			stale.pool = reader
			var got *PlaybackSession
			var ok bool
			switch path {
			case "lookup", "lookup old snapshot":
				got, ok, err = stale.Lookup(id)
			case "finalizable", "finalizable old snapshot":
				got, ok = stale.GetFinalizable(id, id)
			case "alias":
				got, ok = stale.FindFinalizableByClientPlaySessionID(id, "client", "movie", "")
			}
			stale.pool = pool
			if err != nil || !ok || got.UpstreamSessionID != next {
				t.Fatalf("lookup lost a moved play during eviction: %v, %v", ok, err)
			}
		})
	}

	t.Run("alias refresh cannot undo a failed delete", func(t *testing.T) {
		id := t.Name()
		stale.Put(PlaybackSession{ID: id, CompatToken: id, ClientPlaySessionID: "client", UpstreamSessionID: id + "-up"})
		t.Cleanup(func() { stale.Delete(id) })
		unavailable := newUnreachableCompatPool(t)
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = afterPlaybackRead(sync.OnceFunc(func() {
			reader := stale.pool
			stale.pool = unavailable
			stale.Delete(id)
			stale.pool = reader
		}))
		reader, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		stale.pool = reader
		defer func() { stale.pool = pool }()
		stale.invalidateValidation(id, id)
		if _, ok := stale.FindByClientPlaySessionID(id, "client"); ok {
			t.Fatal("alias refresh restored a locally deleted play")
		}
	})

	t.Run("cold route lookup uses a concurrent refresh", func(t *testing.T) {
		id := t.Name()
		mover.Put(PlaybackSession{ID: id, CompatToken: id, RouteItemID: "movie", ClientPlaySessionID: "client"})
		t.Cleanup(func() { mover.Delete(id) })
		cfg := pool.Config()
		// Let another request populate the same cold cache after the first
		// query completes but before the store applies its snapshot.
		cfg.ConnConfig.Tracer = afterPlaybackRead(sync.OnceFunc(func() {
			reader := stale.pool
			stale.pool = pool
			defer func() { stale.pool = reader }()
			if play, _, ok, err := stale.LookupByRoute(id, "movie"); err != nil || !ok || play.ID != id {
				t.Fatalf("winning lookup: %v, %v", ok, err)
			}
		}))
		reader, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		stale.pool = reader
		defer func() { stale.pool = pool }()
		if play, _, ok, err := stale.LookupByRoute(id, "movie"); err != nil || !ok || play.ID != id {
			t.Fatalf("lost the concurrent refresh: %v, %v", ok, err)
		}
	})

	t.Run("expired attach cannot replay", func(t *testing.T) {
		id, old, current := t.Name(), uuid.NewString(), uuid.NewString()
		stale.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: current, UpstreamPlayMethod: "direct"})
		t.Cleanup(func() { stale.Delete(id) })
		attach := func(play *PlaybackSession) error {
			if play.UpstreamSessionID != current {
				return ErrSessionNotFound
			}
			play.UpstreamSessionID = old
			return nil
		}
		if err := stale.mem.Update(id, attach); err != nil {
			t.Fatal(err)
		}
		stale.appendPendingUpdate(id, id, attach)
		stale.ExpireUpstreamSession(old)
		if err := stale.Update(id, func(*PlaybackSession) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if row, ok, err := mover.load(id); err != nil || !ok || row.UpstreamSessionID != current {
			t.Fatal("an owed attach restored the expired upstream")
		}
	})

	for _, action := range []string{"stop", "hide"} {
		t.Run(action+" after expiry evicted the old binding", func(t *testing.T) {
			id, old, next := t.Name(), uuid.NewString(), uuid.NewString()
			stale.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: old, UpstreamPlayMethod: "direct"})
			t.Cleanup(func() { stale.Delete(id) })
			if err := mover.Update(id, func(play *PlaybackSession) error {
				play.UpstreamSessionID = next
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			stale.ExpireUpstreamSession(old)
			stop := func(token string) error {
				if action == "hide" {
					return stale.HideFromRouting(id, token)
				}
				_, err := stale.StageTerminal(id, token, watchsync.ScrobbleEvent{PlaybackSessionID: old}, true)
				return err
			}
			if err := stop("wrong owner"); !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("wrong owner: %v", err)
			}
			if err := stop(id); err != nil {
				t.Fatalf("lost %s after eviction: %v", action, err)
			}
			row, ok, err := mover.load(id)
			if err != nil || !ok || !row.Terminal || row.UpstreamSessionID != next || row.TerminalAuthoritative != (action == "stop") {
				t.Fatal("terminal action did not reach the moved play")
			}
		})
	}

	// The owed write is the attach itself: the row learns the upstream
	// session first, and is then retired by it.
	t.Run("owed attach", func(t *testing.T) {
		id := t.Name()
		stale.Put(PlaybackSession{ID: id, CompatToken: id})
		t.Cleanup(func() { stale.Delete(id) })
		attach := func(session *PlaybackSession) error {
			session.UpstreamSessionID, session.UpstreamPlayMethod = id+"-up", "transcode"
			return nil
		}
		if err := stale.mem.Update(id, attach); err != nil {
			t.Fatal(err)
		}
		stale.appendPendingUpdate(id, id, attach)
		if retired, err := stale.RetireUpstreamSession(id + "-up"); err != nil || !retired {
			t.Fatalf("retire = %v, %v", retired, err)
		}
		if row, ok, err := mover.load(id); err != nil || !ok || !row.Terminal || row.UpstreamSessionID != id+"-up" {
			t.Fatalf("row = %+v, %v, %v; want it retired under its upstream session", row, ok, err)
		}
	})

	// A play that never reached Postgres is hidden where it lives, and no
	// row is written for it.
	t.Run("never persisted", func(t *testing.T) {
		id := t.Name()
		stale.mem.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: id + "-up", UpstreamPlayMethod: "remux"})
		stale.markUnpersisted(id)
		t.Cleanup(func() { stale.Delete(id) })
		if retired, err := stale.RetireUpstreamSession(id + "-up"); err != nil || !retired {
			t.Fatalf("retire = %v, %v", retired, err)
		}
		if _, ok := stale.Get(id); ok {
			t.Fatal("the hidden copy is still routable")
		}
		if _, ok, err := mover.load(id); err != nil || ok {
			t.Fatalf("a row was written for the hidden copy: %v, %v", ok, err)
		}
	})
}

// Interrupt just the write that claims the refused stream. Delivery uses
// the live pool again and must find the stop with the terminal marker.
type failedRefusalWrite struct {
	*DurableCompatPlaybackStore
	offline *pgxpool.Pool
}

func (s *failedRefusalWrite) Update(id string, fn func(*PlaybackSession) error) error {
	pool := s.pool
	s.pool = s.offline
	defer func() { s.pool = pool }()
	return s.DurableCompatPlaybackStore.Update(id, fn)
}

func TestRefusedEncodeRecoversStopDB(t *testing.T) {
	pool := newCompatTestPool(t)
	setup := func(t *testing.T) (*DurableCompatPlaybackStore, *PlaybackHandler, *PlaybackSession) {
		store := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
		play := PlaybackSession{
			ID: t.Name(), CompatToken: t.Name(), ItemID: "movie-1",
			UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", UpstreamMediaFileID: 42,
		}
		store.Put(play)
		t.Cleanup(func() { store.Delete(play.ID) })
		handler, _, _ := newRemoteTranscodeHandler(t, "", &stubRecipeNodeStore{})
		handler.playbackStore = &failedRefusalWrite{store, newUnreachableCompatPool(t)}
		return store, handler, &play
	}
	for _, scenario := range []string{"hidden", "hidden and reloaded", "restarted", "restarted with pending start", "already staged"} {
		t.Run(scenario, func(t *testing.T) {
			store, handler, play := setup(t)
			other := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
			handler.WatchScrobbler = &recordingCompatWatchScrobbler{}
			if scenario == "restarted with pending start" || scenario == "hidden and reloaded" {
				session, err := handler.sessionMgr.GetSession(play.UpstreamSessionID)
				if err != nil {
					t.Fatal(err)
				}
				handler.sendCompatResumeStart(t.Context(), play, session, nil)
			}
			if native, send := handler.claimRefusedEncode(t.Context(), play); native == nil || !send {
				t.Fatal("refusal did not queue a stop")
			}
			binding, ok := other.Get(play.ID)
			if !ok {
				t.Fatal("missing original binding")
			}
			want := play.UpstreamSessionID
			switch scenario {
			case "restarted", "restarted with pending start":
				want = ""
				h := &PlaybackHandler{playbackStore: other}
				// The second server can start later with a clock that runs behind.
				h.recordCompatResumeScrobble(binding, play.UpstreamSessionID, 0, time.Now().Add(-time.Minute))
			case "already staged":
				want = "other-stop"
				if _, err := other.StageTerminal(play.ID, play.CompatToken, watchsync.ScrobbleEvent{PlaybackSessionID: want}, true); err != nil {
					t.Fatal(err)
				}
			default:
				if err := other.HideFromRouting(play.ID, play.CompatToken); err != nil {
					t.Fatal(err)
				}
				if scenario == "hidden and reloaded" {
					store.invalidateValidation(play.ID, play.CompatToken)
					if _, ok := store.Get(play.ID); ok {
						t.Fatal("terminal play remained routable")
					}
					if err := store.loadByCompatToken(play.CompatToken); err != nil {
						t.Fatal(err)
					}
					store.invalidateValidation(play.ID, play.CompatToken)
					_, _ = store.GetFinalizable(play.ID, play.CompatToken)
				}
			}
			got, err := store.ClaimTerminal(play.ID, play.CompatToken, time.Now().Add(time.Minute))
			if want == "" {
				row, ok, loadErr := other.load(play.ID)
				if !errors.Is(err, ErrSessionNotFound) || loadErr != nil || !ok || row.Terminal {
					t.Fatalf("refusal affected a later start: claim = %v, load = %v, row = %+v", err, loadErr, row)
				}
				return
			}
			if err != nil || got == nil || !got.TerminalAuthoritative || got.TerminalScrobbleEvent == nil || got.TerminalScrobbleEvent.PlaybackSessionID != want {
				t.Fatalf("claim = %+v, %v, want stop for %q", got, err, want)
			}
		})
	}

	store, handler, play := setup(t)
	scrobbler := &channelCompatWatchScrobbler{stopEvents: make(chan watchsync.ScrobbleEvent, 1)}
	handler.WatchScrobbler = scrobbler
	handler.teardownRefusedEncode(t.Context(), play)
	select {
	case event := <-scrobbler.stopEvents:
		if event.PlaybackSessionID != play.UpstreamSessionID {
			t.Fatalf("stop for %q, want %q", event.PlaybackSessionID, play.UpstreamSessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lost stop after the database recovered")
	}
	awaitTerminalCompleted(t, store, play.ID, play.CompatToken, "delivered stop remained pending")
}

// TestDurableCompatPlaybackStoreRetryAfterFailedStatement: a retirement whose
// statement fails while the play's attach is still owed hides the copy,
// keeps its owed writes, and reports the error. The retry replays them and
// retires the row in one transaction, so no other replica keeps routing the
// play. A row that another replica attached to its own upstream session in
// the meantime is left alone. The outage is a closed pool for that one call.
func TestDurableCompatPlaybackStoreRetryAfterFailedStatement(t *testing.T) {
	pool := newCompatTestPool(t)
	closed, err := pgxpool.New(t.Context(), os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	stale := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	mover := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("row moved=%v", moved), func(t *testing.T) {
			id := t.Name()
			upstream, wantUpstream := id+"-up", id+"-up"
			stale.Put(PlaybackSession{ID: id, CompatToken: id})
			t.Cleanup(func() { stale.Delete(id) })
			attach := func(session *PlaybackSession) error {
				if session.UpstreamSessionID != "" {
					return errUpstreamReplaced
				}
				session.UpstreamSessionID, session.UpstreamPlayMethod = upstream, "transcode"
				return nil
			}
			if err := stale.mem.Update(id, attach); err != nil {
				t.Fatal(err)
			}
			stale.appendPendingUpdate(id, id, attach)
			stale.pool = closed
			hidden, outageErr := stale.RetireUpstreamSession(upstream)
			stale.pool = pool
			if outageErr == nil || !hidden {
				t.Fatalf("retire during the outage = %v, %v, want the copy hidden and an error to retry on", hidden, outageErr)
			}
			if _, ok := stale.Get(id); ok {
				t.Fatal("the copy is still routable after the failed statement")
			}
			if moved {
				wantUpstream = id + "-other"
				if err := mover.Update(id, func(session *PlaybackSession) error {
					session.UpstreamSessionID, session.UpstreamPlayMethod = wantUpstream, "direct"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}

			if retired, err := stale.RetireUpstreamSession(upstream); err != nil || retired == moved {
				t.Fatalf("retry = %v, %v, want retired = %v", retired, err, !moved)
			}
			if row, ok, err := mover.load(id); err != nil || !ok || row.Terminal == moved || row.UpstreamSessionID != wantUpstream {
				t.Fatalf("row = %+v, %v, %v; want terminal = %v on %s", row, ok, err, !moved, wantUpstream)
			}
			if _, ok := mover.Get(id); ok != moved {
				t.Fatalf("the other replica routes the play = %v, want %v", ok, moved)
			}
			if stale.hasPendingUpdates(id) {
				t.Fatal("the stale replica still owes writes")
			}
		})
	}
}

// TestDurableCompatPlaybackStoreRetireHidesCopyWhenReplayFails: the statement
// matches nothing because the row never received the attach, and replaying
// the owed attach then fails. That is a failed retirement, not an answer
// from the row: the copy is hidden with its owed writes and the error is
// reported, so the retry finishes it. The replay fails on a row another
// transaction holds locked; the store's connections give up on the lock
// after 200ms.
func TestDurableCompatPlaybackStoreRetireHidesCopyWhenReplayFails(t *testing.T) {
	pool := newCompatTestPool(t)
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["lock_timeout"] = "200ms"
	impatient, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(impatient.Close)
	stale := NewDurableCompatPlaybackStore(impatient, time.Hour, nil)
	other := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	id := t.Name()
	upstream := id + "-up"
	stale.Put(PlaybackSession{ID: id, CompatToken: id})
	t.Cleanup(func() { stale.Delete(id) })
	attach := func(session *PlaybackSession) error {
		if session.UpstreamSessionID != "" {
			return errUpstreamReplaced
		}
		session.UpstreamSessionID, session.UpstreamPlayMethod = upstream, "transcode"
		return nil
	}
	if err := stale.mem.Update(id, attach); err != nil {
		t.Fatal(err)
	}
	stale.appendPendingUpdate(id, id, attach)

	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM jellycompat_playback_sessions WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	hidden, replayErr := stale.RetireUpstreamSession(upstream)
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if replayErr == nil || !hidden {
		t.Fatalf("retire with a failed replay = %v, %v, want the copy hidden and an error to retry on", hidden, replayErr)
	}
	if _, ok := stale.Get(id); ok {
		t.Fatal("the copy still routes the ended upstream session")
	}

	if retired, err := stale.RetireUpstreamSession(upstream); err != nil || !retired {
		t.Fatalf("retry = %v, %v, want the row retired", retired, err)
	}
	if row, ok, err := other.load(id); err != nil || !ok || !row.Terminal || row.UpstreamSessionID != upstream {
		t.Fatalf("row = %+v, %v, %v; want it retired under its upstream session", row, ok, err)
	}
	if _, ok := other.Get(id); ok {
		t.Fatal("another replica still routes the play")
	}
}

// TestDurableCompatPlaybackStoreDropsRejectedPendingUpdate: a write queued
// after a DB failure that no longer applies to the row (its compare-and-swap
// lost to another replica meanwhile) is dropped instead of blocking every
// later write to the session.
func TestDurableCompatPlaybackStoreDropsRejectedPendingUpdate(t *testing.T) {
	pool := newCompatTestPool(t)
	store := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	id := t.Name()
	store.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: "up-0"})
	t.Cleanup(func() { store.Delete(id) })
	store.appendPendingUpdate(id, id, func(*PlaybackSession) error { return errUpstreamReplaced })

	if err := store.Update(id, func(current *PlaybackSession) error {
		current.ClientPlaySessionID = "client-psid"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	row, ok, err := store.load(id)
	if err != nil || !ok {
		t.Fatalf("load row: %v, %v", ok, err)
	}
	if row.ClientPlaySessionID != "client-psid" {
		t.Fatalf("row ClientPlaySessionID = %q, want the update persisted", row.ClientPlaySessionID)
	}
	if store.hasPendingUpdates(id) {
		t.Fatal("rejected pending update is still queued")
	}
}
