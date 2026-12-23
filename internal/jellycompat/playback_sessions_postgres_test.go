package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/google/uuid"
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
