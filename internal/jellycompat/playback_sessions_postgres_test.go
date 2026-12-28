package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

// A play reported on for longer than staticStreamGrantIdle must still grant a
// seek that carries no credential. The report reads the play back from its row,
// and has to see how old the row's activity is to refresh it.
func TestProgressReportsKeepDurableAddressGrantDB(t *testing.T) {
	pool := newCompatTestPool(t)
	const client = "198.51.100.77"
	// touchStaticStreamGrant reads the real clock, so the report happens now.
	reported := time.Now()
	clock := reported.Add(-staticStreamGrantTouchInterval - time.Minute)
	store := NewDurableCompatPlaybackStore(pool, 24*time.Hour, func() time.Time { return clock })
	id := t.Name()
	store.Put(PlaybackSession{
		ID: id, CompatToken: id, UpstreamSessionID: id, RouteItemID: id, ClientIP: client, ClientPeer: client,
		MediaSources: []PlaybackMediaSource{{ID: "source"}},
	})
	t.Cleanup(func() { store.Delete(id) })

	clock = reported
	play, ok := store.Get(id)
	if !ok {
		t.Fatal("the reported play is gone")
	}
	generation := store.tokenGenerationSnapshot(id)
	touchStaticStreamGrant(store, play, false)

	// A token read started before the refresh finishes afterwards. If the
	// database then goes away, the local grant must still reflect the report.
	store.applyCompatTokenSnapshot(id, []PlaybackSession{*play}, generation)
	clock = reported.Add(staticStreamGrantIdle - time.Minute)
	if grants := store.mem.FindStreamGrants(id, "source", client, client, staticStreamGrantIdle); len(grants) != 1 {
		t.Error("an older snapshot undid the refresh during database fallback")
	}
	if grants := store.FindStreamGrants(id, "source", client, client, staticStreamGrantIdle); len(grants) != 1 {
		t.Fatalf("grants = %d, want the play reported on within the last two hours", len(grants))
	}
}

// A refresh the database refuses is only a missed refresh. This server must
// still follow the play when another one moves it to a new native session, or
// it sends progress to the one that was replaced. A refresh that succeeds must
// send any write the database refused earlier, for the same reason.
func TestFailedGrantRefreshKeepsFollowingThePlayDB(t *testing.T) {
	pool := newCompatTestPool(t)
	impatient := pool.Config()
	impatient.ConnConfig.RuntimeParams["lock_timeout"] = "50ms"
	herePool, err := pgxpool.NewWithConfig(t.Context(), impatient)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(herePool.Close)
	// touchStaticStreamGrant reads the real clock, so the report happens now.
	reported := time.Now()
	clock := reported.Add(-staticStreamGrantTouchInterval - time.Minute)
	now := func() time.Time { return clock }
	here, there := NewDurableCompatPlaybackStore(herePool, 24*time.Hour, now), NewDurableCompatPlaybackStore(pool, 24*time.Hour, now)
	id := t.Name()
	there.Put(PlaybackSession{ID: id, CompatToken: id, UpstreamSessionID: "replaced", RouteItemID: id, ClientIP: "198.51.100.80"})
	t.Cleanup(func() { there.Delete(id) })

	refused := func(write func()) {
		t.Helper()
		tx, err := pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(t.Context(), `SELECT 1 FROM jellycompat_playback_sessions WHERE id = $1 FOR UPDATE`, id); err != nil {
			t.Fatal(err)
		}
		write()
	}

	play, ok := here.Get(id)
	if !ok {
		t.Fatal("the reported play is gone")
	}
	refused(func() { touchStaticStreamGrant(here, play, false) })
	if err := there.Update(id, func(s *PlaybackSession) error { s.UpstreamSessionID = "current"; return nil }); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(compatCacheRevalidationInterval)
	if play, ok = here.Get(id); !ok || play.UpstreamSessionID != "current" {
		t.Fatalf("play = %+v, want the session the other server moved it to", play)
	}

	refused(func() {
		if err := here.Update(id, func(s *PlaybackSession) error { s.ClientName = "owed"; return nil }); err == nil {
			t.Fatal("the write was not refused")
		}
	})
	clock = reported
	touchStaticStreamGrant(here, play, false)
	clock = clock.Add(compatCacheRevalidationInterval)
	if play, ok = there.Get(id); !ok || play.ClientName != "owed" {
		t.Fatalf("play = %+v, want the write refused earlier", play)
	}

	// A stop on the other server invalidates the queued write. A report
	// rejected by that row must not invalidate the in-flight read of the stop.
	refused(func() {
		if err := here.Update(id, func(s *PlaybackSession) error { s.ClientName = "later"; return nil }); err == nil {
			t.Fatal("the write was not refused")
		}
	})
	if _, err := there.StageTerminal(id, id, watchsync.ScrobbleEvent{}, true); err != nil {
		t.Fatal(err)
	}
	generation := here.tokenGenerationSnapshot(id)
	stopped, ok, err := here.load(id)
	if err != nil || !ok || !stopped.Terminal {
		t.Fatal("the other server did not stop the play")
	}
	play.UpdatedAt = reported.Add(-staticStreamGrantTouchInterval - time.Minute)
	touchStaticStreamGrant(here, play, false)
	here.applyCompatTokenSnapshot(id, []PlaybackSession{*stopped}, generation)
	if _, ok := here.mem.Get(id); ok {
		t.Fatal("a rejected refresh hid the other server's stop")
	}
}

// Reject the queued change but allow a timestamp-only write. A failed replay
// must leave the next progress report eligible to try again immediately.
func TestGrantRefreshRetriesFailedReplayDB(t *testing.T) {
	cfg := newCompatTestPool(t).Config()
	cfg.MaxConns = 1 // Keep the temporary table on one connection.
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE jellycompat_playback_sessions (
			LIKE public.jellycompat_playback_sessions INCLUDING ALL,
			CONSTRAINT refuse_replay CHECK (data->>'ClientName' <> 'owed')
		)`); err != nil {
		t.Fatal(err)
	}

	id := t.Name()
	clock := time.Now().Add(-staticStreamGrantTouchInterval - time.Minute)
	store := NewDurableCompatPlaybackStore(pool, 24*time.Hour, func() time.Time { return clock })
	store.Put(PlaybackSession{ID: id, CompatToken: id, ClientIP: "198.51.100.81", UpstreamSessionID: id})
	if err := store.Update(id, func(s *PlaybackSession) error { s.ClientName = "owed"; return nil }); err == nil {
		t.Fatal("the write was not refused")
	}
	report := func() {
		t.Helper()
		play, ok := store.Get(id)
		if !ok {
			t.Fatal("the reported play is gone")
		}
		touchStaticStreamGrant(store, play, false)
	}

	clock = time.Now()
	report()
	if row, ok, err := store.load(id); err != nil || !ok || !row.UpdatedAt.Before(clock) {
		t.Errorf("activity advanced despite failed replay: found=%v err=%v", ok, err)
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE jellycompat_playback_sessions DROP CONSTRAINT refuse_replay`); err != nil {
		t.Fatal(err)
	}
	report()
	row, ok, err := store.load(id)
	if err != nil || !ok || row.ClientName != "owed" || row.UpdatedAt.Before(clock) {
		t.Fatalf("the next report did not persist the queued change and activity: found=%v err=%v", ok, err)
	}
}

// An attach that fails to persist stops its native session. Neither a ping
// nor a late report for the previous stream may publish that attachment.
func TestPingDoesNotPublishFailedAttachmentDB(t *testing.T) {
	pool := newCompatTestPool(t)
	store := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	id := t.Name()
	store.Put(PlaybackSession{ID: id, CompatToken: id})
	t.Cleanup(func() { store.Delete(id) })
	manager := &testCompatSessionManager{}
	h := &PlaybackHandler{playbackStore: store, sessionMgr: manager}
	caller := &Session{Token: id, StreamAppUserID: 1}
	store.pool = newUnreachableCompatPool(t)
	_, err := h.ensureUpstreamPlayback(t.Context(), caller, id, PlaybackMediaSource{FileID: 1}, "direct")
	store.pool = pool
	if err == nil || len(manager.stopCalls) != 1 {
		t.Fatal("the failed attachment did not stop its native session")
	}

	rec := httptest.NewRecorder()
	h.HandleSessionPlayingPing(rec, viewerRequest("POST", "/?playSessionId="+id, "", "", "", caller))
	if rec.Code != 204 {
		t.Fatalf("ping returned %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.HandleSessions(rec, viewerRequest("GET", "/Sessions", "", "", "", caller))
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("sessions after ping = %d %s, want no active play", rec.Code, rec.Body)
	}

	other := id + "-switch"
	store.Put(PlaybackSession{ID: other, CompatToken: id, ClientIP: "198.51.100.82", UpstreamSessionID: "original"})
	t.Cleanup(func() { store.Delete(other) })
	report, ok := store.Get(other)
	if !ok {
		t.Fatal("missing original play")
	}
	report.UpdatedAt = time.Now().Add(-staticStreamGrantTouchInterval - time.Minute)
	store.pool = newUnreachableCompatPool(t)
	_, err = h.ensureUpstreamPlayback(t.Context(), caller, other, PlaybackMediaSource{FileID: 2}, "direct")
	store.pool = pool
	if err == nil || len(manager.stopCalls) != 2 {
		t.Fatal("the failed switch did not stop its native session")
	}
	touchStaticStreamGrant(store, report, false)
	if row, ok, err := store.load(other); err != nil || !ok || row.UpstreamSessionID != "original" {
		t.Fatal("a late report published the stopped replacement session")
	}
}

// Run one operation between the database read and publication of its result.
type afterPlayRead struct{ run func() }

func (*afterPlayRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (hook *afterPlayRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	if run := hook.run; run != nil {
		hook.run = nil
		run()
	}
}

func TestPlaybackLookupOverlappingActivityDB(t *testing.T) {
	pool := newCompatTestPool(t)
	hook := &afterPlayRead{}
	cfg := pool.Config()
	cfg.MaxConns = 2
	cfg.ConnConfig.Tracer = hook
	local, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(local.Close)
	id := t.Name()
	now := time.Now().Add(-staticStreamGrantTouchInterval - time.Minute)
	store := NewDurableCompatPlaybackStore(local, time.Hour, func() time.Time { return now })
	store.Put(PlaybackSession{ID: id, CompatToken: id, ClientIP: "198.51.100.83", UpstreamSessionID: "old"})
	t.Cleanup(func() { store.Delete(id) })
	report, ok := store.Get(id)
	if !ok {
		t.Fatal("missing original play")
	}
	now = time.Now()
	hook.run = func() {
		if err := store.TouchActiveForToken(t.Context(), id, id); err != nil {
			t.Error(err)
		}
	}
	if play, ok := store.Get(id); !ok || play.UpdatedAt.Before(now) {
		t.Error("an older lookup undid an acknowledged ping")
	}

	// Expiry evicts the old binding here after another server moved the
	// play. A late report must not throw away the lookup of the new binding.
	there := NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	if err := there.Update(id, func(s *PlaybackSession) error { s.UpstreamSessionID = "new"; return nil }); err != nil {
		t.Fatal(err)
	}
	store.ExpireUpstreamSession("old")
	hook.run = func() { touchStaticStreamGrant(store, report, false) }
	if play, ok := store.Get(id); !ok || play.UpstreamSessionID != "new" {
		t.Fatal("a late report hid the replacement play")
	}
}

// Two accounts can play one item from the same address. A request without a
// credential gets the play that was active last, also on a server whose cache
// has not seen that activity yet.
func TestStreamGrantsFollowStoredActivityDB(t *testing.T) {
	pool := newCompatTestPool(t)
	const client = "198.51.100.78"
	clock := time.Now()
	now := func() time.Time { return clock }
	here, there := NewDurableCompatPlaybackStore(pool, time.Hour, now), NewDurableCompatPlaybackStore(pool, time.Hour, now)
	item := t.Name()
	active, idle := item+"-active", item+"-idle"
	for _, id := range []string{active, idle} {
		here.Put(PlaybackSession{
			ID: id, CompatToken: id, UpstreamSessionID: id, RouteItemID: item, ClientIP: client, ClientPeer: client,
			MediaSources: []PlaybackMediaSource{{ID: "source"}},
		})
		t.Cleanup(func() { here.Delete(id) })
		clock = clock.Add(time.Second)
		if _, ok := there.Get(id); !ok {
			t.Fatalf("play %s is gone", id)
		}
	}
	if err := here.Update(active, func(*PlaybackSession) error { return nil }); err != nil {
		t.Fatal(err)
	}
	grants := there.FindStreamGrants(item, "source", client, client, staticStreamGrantIdle)
	if len(grants) != 2 || grants[0].ID != active {
		t.Fatalf("grants = %+v, want both plays, %s first", grants, active)
	}
}

// Many people can share one address, behind a proxy or carrier NAT. Their newer
// plays of other titles must not hide a play that still grants its stream, also
// when the request spells the item's id with dashes and the play without.
func TestStreamGrantsSurviveBusyAddressDB(t *testing.T) {
	pool := newCompatTestPool(t)
	const client = "198.51.100.79"
	clock := time.Now()
	store := NewDurableCompatPlaybackStore(pool, time.Hour, func() time.Time { return clock })
	item := uuid.NewString()
	put := func(id, routeItemID string) {
		store.Put(PlaybackSession{
			ID: id, CompatToken: id, UpstreamSessionID: id, RouteItemID: routeItemID, ClientIP: client, ClientPeer: client,
			MediaSources: []PlaybackMediaSource{{ID: "source"}},
		})
		t.Cleanup(func() { store.Delete(id) })
	}
	wanted := t.Name()
	put(wanted, strings.ReplaceAll(item, "-", ""))
	clock = clock.Add(time.Second)
	for i := range 32 {
		put(fmt.Sprintf("%s-%d", wanted, i), uuid.NewString())
	}
	grants := store.FindStreamGrants(item, "source", client, client, staticStreamGrantIdle)
	if len(grants) != 1 || grants[0].ID != wanted {
		t.Fatalf("grants = %+v, want only the play of the requested item", grants)
	}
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
