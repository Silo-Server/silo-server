package remote

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

func TestSyncWaiterScope(t *testing.T) {
	service := New(nil, nil)
	phone := Actor{1, "profile", "phone"}
	tv := Actor{1, "profile", "tv"}
	first, done := service.subscribe(phone)
	defer done()
	duplicate, closeDuplicate := service.subscribe(phone)
	closeDuplicate()
	if duplicate != nil {
		t.Fatal("a second request for the same login would also poll the database")
	}
	other, cleanup := service.subscribe(tv)
	defer cleanup()
	if first == nil || other == nil {
		t.Fatal("each login needs its own outstanding wait")
	}
	service.notify(viewer{phone.UserID, phone.ProfileID})
	for _, ch := range []<-chan struct{}{first, other} {
		select {
		case <-ch:
		default:
			t.Fatal("roster change did not wake both players")
		}
	}
	next, cancel := service.subscribe(phone)
	cancel()
	retry, stop := service.subscribe(phone)
	defer stop()
	if next == nil || retry == nil {
		t.Fatal("notification or cancellation left the login unable to wait")
	}
}

type failingEventBus struct {
	cache.EventBus
	err error
}

func (b failingEventBus) Subscribe(context.Context, string, cache.EventHandler) error { return b.err }
func (b failingEventBus) Publish(context.Context, string, cache.Event) error          { return b.err }

func TestWaitFallbackPollIntervalDependsOnEventBusSubscription(t *testing.T) {
	actor := Actor{UserID: 7, ProfileID: "viewer", LoginID: "tv"}

	cases := []struct {
		name         string
		setup        func(*testing.T, *Service)
		wantInterval time.Duration
	}{
		{
			name:         "no event bus keeps 1s fallback",
			setup:        func(*testing.T, *Service) {},
			wantInterval: time.Second,
		},
		{
			name: "failed subscribe keeps 1s fallback",
			setup: func(t *testing.T, s *Service) {
				t.Helper()
				if err := s.UseEventBus(t.Context(), failingEventBus{err: errors.New("subscribe failed")}); err == nil {
					t.Fatal("expected UseEventBus to fail")
				}
			},
			wantInterval: time.Second,
		},
		{
			name: "successful subscribe widens fallback to 5s",
			setup: func(t *testing.T, s *Service) {
				t.Helper()
				if err := s.UseEventBus(t.Context(), &loopbackBus{}); err != nil {
					t.Fatalf("UseEventBus failed: %v", err)
				}
			},
			wantInterval: 5 * time.Second,
		},
		{
			name: "failed resubscribe resets fallback to 1s",
			setup: func(t *testing.T, s *Service) {
				t.Helper()
				if err := s.UseEventBus(t.Context(), &loopbackBus{}); err != nil {
					t.Fatalf("initial UseEventBus failed: %v", err)
				}
				if err := s.UseEventBus(t.Context(), failingEventBus{err: errors.New("redis down")}); err == nil {
					t.Fatal("expected second UseEventBus to fail")
				}
			},
			wantInterval: time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New(nil, nil)
			tc.setup(t, s)

			ticks := make(chan time.Time, 1)
			var gotInterval time.Duration
			var stopped bool
			s.waitTicker = func(d time.Duration) (<-chan time.Time, func()) {
				gotInterval = d
				return ticks, func() { stopped = true }
			}
			var checks int
			s.readRevision = func(_ context.Context, got Actor) (int64, error) {
				checks++
				if got != actor {
					t.Errorf("readRevision actor = %+v, want %+v", got, actor)
				}
				return 4, nil
			}

			ch, unsubscribe := s.subscribe(actor)
			defer unsubscribe()
			ticks <- time.Now()

			if err := s.wait(t.Context(), actor, ch, SyncRequest{WaitMS: 5000, Revision: 3}); err != nil {
				t.Fatalf("wait returned error: %v", err)
			}
			if gotInterval != tc.wantInterval {
				t.Fatalf("fallback poll interval = %v, want %v", gotInterval, tc.wantInterval)
			}
			if !stopped {
				t.Fatal("wait did not stop its fallback ticker")
			}
			if checks != 1 {
				t.Fatalf("fallback revision checks = %d, want 1", checks)
			}
		})
	}
}

func TestSyncRunsPostTimeoutChangeWithFreshServerMS(t *testing.T) {
	s := New(nil, nil)
	if err := s.UseEventBus(t.Context(), &loopbackBus{}); err != nil {
		t.Fatalf("UseEventBus failed: %v", err)
	}

	var gotInterval time.Duration
	s.waitTicker = func(d time.Duration) (<-chan time.Time, func()) {
		gotInterval = d
		return make(chan time.Time), func() {}
	}

	type changeCall struct {
		register  bool
		hasMutate bool
	}
	var calls []changeCall
	s.runChange = func(_ context.Context, _ Actor, register bool, mutate mutation) (Snapshot, error) {
		calls = append(calls, changeCall{register: register, hasMutate: mutate != nil})
		serverMS := int64(1_000)
		if len(calls) > 1 {
			serverMS = 2_500
		}
		return Snapshot{SelfID: "dev-1", Revision: 7, ServerMS: serverMS}, nil
	}

	actor := Actor{UserID: 7, ProfileID: "viewer", LoginID: "tv"}
	snap, err := s.Sync(t.Context(), actor, SyncRequest{
		Name:     "Office",
		Platform: "tvos",
		Revision: 7,
		WaitMS:   15,
	})
	if err != nil {
		t.Fatalf("Sync returned error: %v", err)
	}
	if gotInterval != 5*time.Second {
		t.Fatalf("fallback poll interval = %v, want 5s", gotInterval)
	}
	if len(calls) != 2 {
		t.Fatalf("change calls = %d, want 2 (%+v)", len(calls), calls)
	}
	if !calls[0].register || !calls[0].hasMutate {
		t.Fatalf("first change call = %+v, want register=true hasMutate=true", calls[0])
	}
	if calls[1].register || calls[1].hasMutate {
		t.Fatalf("post-timeout change call = %+v, want register=false hasMutate=false", calls[1])
	}
	if snap.ServerMS != 2_500 {
		t.Fatalf("post-timeout snapshot ServerMS = %d, want 2500", snap.ServerMS)
	}
}

// A live channel is not a playback session, and it still takes one of the
// account's streams: another screen is not invited for a stream it cannot have.
func TestLiveChannelLeavesNoRoomForAnotherScreenDB(t *testing.T) {
	ctx := t.Context()
	pool, user, _, title, start, must := transferFixture(t)
	manager := playback.NewSessionManager(2, 0)
	live := 0
	manager.SetOtherStreams(func(context.Context, int) (int, int, error) { return live, 0, nil })
	service := New(pool, manager)
	source := Actor{user, "viewer", uuid.NewString()}
	session := start(source, uuid.NewString())
	src, err := service.Sync(ctx, source, SyncRequest{Name: "Office", Platform: "tvos", SessionID: session, ContentID: title, Position: 49})
	must(err)
	dst, err := service.Sync(ctx, Actor{user, "viewer", uuid.NewString()}, SyncRequest{Name: "Bedroom", Platform: "android_tv"})
	must(err)
	add := func() string {
		t.Helper()
		room, err := service.Operate(ctx, source, OperationRequest{ID: uuid.NewString(), Action: "add", SourceID: src.SelfID, SessionID: session, TargetIDs: []string{dst.SelfID}})
		must(err)
		return room.Operations[len(room.Operations)-1].Reason
	}
	live = 1
	if reason := add(); reason != reasonStreamLimit {
		t.Fatalf("with a live channel playing, the add ended as %q, want %q", reason, reasonStreamLimit)
	}
	live = 0
	if reason := add(); reason != "" {
		t.Fatalf("with a stream free, the add ended as %q", reason)
	}
}

// Two API instances race to move the same native session. The recipient
// must acknowledge only the matching attempt, after the original ends.
func TestRemoteTransferAcrossReplicasDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, title, start, must := transferFixture(t)
	attempts := planstore.NewPostgres(pool)
	left := New(pool, playback.NewSessionManager(1, 1))
	right := New(pool, playback.NewSessionManager(1, 1))
	source := Actor{user, "viewer", uuid.NewString()}
	dest := Actor{user, "viewer", uuid.NewString()}
	session := start(source, uuid.NewString())
	playing := SyncRequest{Name: "Office", Platform: "tvos", SessionID: session, ContentID: title, Position: 49, Paused: true}
	idle := SyncRequest{Name: "Bedroom", Platform: "android_tv"}
	src, err := left.Sync(ctx, source, playing)
	must(err)
	if _, err := left.Sync(ctx, dest, playing); !errors.Is(err, ErrConflict) {
		t.Fatalf("unrelated login claimed playback: %v", err)
	}
	dst, err := right.Sync(ctx, dest, idle)
	must(err)
	outsider, err := right.Sync(ctx, Actor{user, "other", uuid.NewString()}, idle)
	must(err)
	if len(outsider.Devices) != 1 || len(dst.Devices) != 2 {
		t.Fatal("profile directory scope")
	}
	denied, err := left.Operate(ctx, source, OperationRequest{ID: uuid.NewString(), Action: "add", SourceID: src.SelfID, SessionID: session, TargetIDs: []string{dst.SelfID}})
	must(err)
	if len(denied.Operations) != 1 || denied.Operations[0].Reason != "stream_limit_reached" {
		t.Fatal("add did not quote the full account before inviting the TV")
	}
	move := OperationRequest{Action: "move", SourceID: src.SelfID, SessionID: session, TargetIDs: []string{dst.SelfID}}
	raceMoves(t, source, move, left, right)
	dst, err = right.Sync(ctx, dest, idle)
	must(err)
	if len(dst.Commands) != 1 || dst.Commands[0].Action != "offer" {
		t.Fatalf("offer: %+v", dst.Commands)
	}
	accept := response(dst.Commands[0], "ready")
	if _, err = left.Respond(ctx, source, accept); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claimed another device's offer: %v", err)
	}
	_, err = left.Respond(ctx, dest, accept)
	must(err)
	src, err = right.Sync(ctx, source, playing)
	must(err)
	if len(src.Commands) != 1 || src.Commands[0].Action != "yield" {
		t.Fatalf("yield: %+v", src.Commands)
	}
	stop := response(src.Commands[0], "ended")
	if _, err = left.Respond(ctx, source, stop); !errors.Is(err, ErrConflict) {
		t.Fatalf("yield while still active: %v", err)
	}
	_, _, err = attempts.StopAttempt(ctx, session, uuid.NewString(), nil)
	must(err)
	if _, err := right.sessions.StartSessionWithFilesContext(ctx, user, "other", file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("other profile stole a slot during yield: %v", err)
	}
	_, err = right.Respond(ctx, source, stop)
	must(err)
	dst, err = left.Sync(ctx, dest, idle)
	must(err)
	if len(dst.Commands) != 1 || dst.Commands[0].Action != "start" || dst.Commands[0].Position != 49 {
		t.Fatalf("start: %+v", dst.Commands)
	}
	confirm := response(dst.Commands[0], "started")
	confirm.SessionID = start(dest, uuid.NewString())
	if _, err = right.Respond(ctx, dest, confirm); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong attempt: %v", err)
	}
	_, _, err = attempts.StopAttempt(ctx, confirm.SessionID, uuid.NewString(), nil)
	must(err)
	request := playback.StartRequestV3{PlaybackAttemptID: dst.Commands[0].PlaybackAttemptID, AllowAlternateVersions: new(false), StartPosition: new(49.0)}
	if _, err := left.sessions.StartSessionWithFilesContext(WithAttempt(ctx, request, source.LoginID), user, source.ProfileID, file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrPlaybackNotAllowed) {
		t.Fatalf("reservation redeemed by wrong device: %v", err)
	}
	mounted, err := right.sessions.StartSessionWithFilesContext(WithAttempt(ctx, request, dest.LoginID), user, dest.ProfileID, file, file, playback.PlayDirect, false)
	must(err)
	confirm.SessionID = mounted.ID
	must(attempts.SaveAttempt(ctx, playback.AttemptRecordV3{PlaybackAttemptID: request.PlaybackAttemptID, SessionID: mounted.ID, UserID: user, ProfileID: dest.ProfileID, LoginSessionID: dest.LoginID, RequestedMediaFileID: file, EffectiveMediaFileID: file, CurrentPlanID: "playing", ExpiresAt: time.Now().Add(time.Hour)}))
	// Losing the first-frame acknowledgement must never start two copies.
	if _, err := left.Respond(ctx, dest, response(dst.Commands[0], statusFailed)); !errors.Is(err, ErrConflict) {
		t.Fatalf("restored while destination active: %v", err)
	}
	final, err := right.Respond(ctx, dest, confirm)
	must(err)
	again, err := left.Respond(ctx, dest, confirm)
	must(err)
	if final.Revision != again.Revision || len(again.Commands) > 0 || len(again.Operations) != 0 {
		t.Fatal("lost acknowledgement was not idempotent or operation leaked")
	}
	_, _, err = attempts.StopAttempt(ctx, mounted.ID, uuid.NewString(), nil)
	must(err)
	must(right.sessions.StopSession(mounted.ID))
	next, err := left.sessions.StartSessionWithFilesContext(ctx, user, "other", file, file, playback.PlayDirect, false)
	must(err)
	must(left.sessions.StopSession(next.ID))

}

// Both managers start with an empty in-memory count. Only the database
// sees the other replica's startup, before either publishes its lifecycle.
func TestCapacityBeforeLifecycleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires a migrated PostgreSQL test database")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "remote-"+uuid.NewString()).Scan(&user); err != nil {
		t.Fatal(err)
	}
	deferExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
	for _, tc := range []struct {
		streams, encoders int
		limit             error
	}{{1, 0, playback.ErrTooManyStreams}, {0, 1, playback.ErrTooManyTranscodes}} {
		nodes := []*playback.SessionManager{playback.NewSessionManager(tc.streams, tc.encoders), playback.NewSessionManager(tc.streams, tc.encoders)}
		type start struct {
			owner   *playback.SessionManager
			session *playback.Session
			err     error
		}
		results := make(chan start, 2)
		for _, m := range nodes {
			New(pool, m)
			go func() {
				s, e := m.StartSessionWithFilesContext(ctx, user, uuid.NewString(), 42, 42, playback.PlayTranscode, false)
				results <- start{m, s, e}
			}()
		}
		first, second := <-results, <-results
		if first.err != nil {
			first, second = second, first
		}
		if first.err != nil || !errors.Is(second.err, tc.limit) {
			t.Fatalf("wanted one winner and %v; got %v, %v", tc.limit, first.err, second.err)
		}
		if err := first.owner.FinishSession(ctx, first.session.ID); err != nil {
			t.Fatal(err)
		}
		if s, e := second.owner.StartSessionWithFilesContext(ctx, user, "other", 42, 42, playback.PlayTranscode, false); e != nil {
			t.Fatal(e)
		} else if err := second.owner.FinishSession(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func deferExec(t *testing.T, pool *pgxpool.Pool, sql string, arg any) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), sql, arg); err != nil {
			t.Error(err)
		}
	})
}

func transferFixture(t *testing.T) (*pgxpool.Pool, int, int, string, func(Actor, string) string, func(error)) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires a migrated PostgreSQL test database")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	title := "remote-" + uuid.NewString()
	var user, folder, file int
	must(pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES ($1,'user') RETURNING id`, title).Scan(&user))
	deferExec(t, pool, `DELETE FROM users WHERE id=$1`, user)
	must(pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, title).Scan(&folder))
	deferExec(t, pool, `DELETE FROM media_folders WHERE id=$1`, folder)
	_, err = pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title) VALUES($1,'movie',$1)`, title)
	must(err)
	deferExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, title)
	must(pool.QueryRow(ctx, `INSERT INTO media_files(content_id,media_folder_id,file_path) VALUES($1,$2,$3) RETURNING id`, title, folder, "/fixtures/"+title+".mkv").Scan(&file))
	attempts := planstore.NewPostgres(pool)
	start := func(actor Actor, id string) string {
		t.Helper()
		session := uuid.NewString()
		must(attempts.SaveAttempt(ctx, playback.AttemptRecordV3{PlaybackAttemptID: id, SessionID: session, UserID: user, ProfileID: actor.ProfileID, LoginSessionID: actor.LoginID, RequestedMediaFileID: file, EffectiveMediaFileID: file, CurrentPlanID: "playing", ExpiresAt: time.Now().Add(time.Hour)}))
		return session
	}

	return pool, user, file, title, start, must
}

func raceMoves(t *testing.T, source Actor, move OperationRequest, left, right *Service) {
	t.Helper()
	ctx := t.Context()
	results := make(chan error, 2)
	for _, node := range []*Service{left, right} {
		go func() {
			req := move
			req.ID = uuid.NewString()
			_, err := node.Operate(ctx, source, req)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrConflict) {
		t.Fatalf("move winners: %v %v", first, second)
	}

}

func TestFailedReservationCanRestoreBeforeAttemptCommitDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, title, start, must := transferFixture(t)
	plans := planstore.NewPostgres(pool)
	api := New(pool, playback.NewSessionManager(1, 1))
	a, b := Actor{user, "profile", uuid.NewString()}, Actor{user, "profile", uuid.NewString()}
	session := start(a, uuid.NewString())
	playing := SyncRequest{Name: "Player", Platform: "android_tv", SessionID: session, ContentID: title}
	idle := SyncRequest{Name: "Remote", Platform: "ios"}
	src, err := api.Sync(ctx, a, playing)
	must(err)
	dst, err := api.Sync(ctx, b, idle)
	must(err)
	op := OperationRequest{ID: uuid.NewString(), Action: actionMove, SourceID: src.SelfID, SessionID: session, TargetIDs: []string{dst.SelfID}}
	dst, err = api.Operate(ctx, b, op)
	must(err)
	_, err = api.Respond(ctx, b, response(dst.Commands[0], resultReady))
	must(err)
	src, err = api.Sync(ctx, a, playing)
	must(err)
	_, _, err = plans.StopAttempt(ctx, session, uuid.NewString(), nil)
	must(err)
	_, err = api.Respond(ctx, a, response(src.Commands[0], resultEnded))
	must(err)
	dst, err = api.Sync(ctx, b, idle)
	must(err)
	cmd := dst.Commands[0]
	launchCtx := WithAttempt(ctx, playback.StartRequestV3{PlaybackAttemptID: cmd.PlaybackAttemptID, AllowAlternateVersions: new(false), StartPosition: new(0.0)}, b.LoginID)
	launched, err := api.sessions.StartSessionWithFilesContext(launchCtx, user, b.ProfileID, file, file, playback.PlayDirect, false)
	must(err)
	// This is the native transport rollback, before SaveAttempt.
	must(api.sessions.StopSession(launched.ID))
	_, err = api.Respond(ctx, b, response(cmd, statusFailed))
	must(err)
	src, err = api.Sync(ctx, a, SyncRequest{Name: playing.Name, Platform: playing.Platform})
	must(err)
	if len(src.Commands) != 1 || src.Commands[0].Action != commandRestore {
		t.Fatal("failed start did not return capacity to the source")
	}
	if _, err := api.sessions.StartSessionWithFilesContext(launchCtx, user, b.ProfileID, file, file, playback.PlayDirect, false); !errors.Is(err, playback.ErrPlaybackNotAllowed) {
		t.Fatalf("expired reservation reopened: %v", err)
	}
}

func TestAbandonedLifecycleDoesNotHoldCapacityDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, _, _, must := transferFixture(t)
	api := New(pool, playback.NewSessionManager(1, 1))
	_, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle(session_id,frontend,state,seq,user_id,profile_id,media_file_id,requested_media_file_id,started_at,updated_at,start_facts)
 VALUES($1,'native','playing',1,$2,'viewer',$3,$3,now()-interval '5 minutes',now()-interval '4 minutes','{"play_method":"transcode"}')`, uuid.NewString(), user, file)
	must(err)
	play, err := api.sessions.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayTranscode, false)
	must(err)
	must(api.sessions.StopSession(play.ID))
}

func TestStalledPlaybackFreesOnlyStreamAcrossReplicasDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, _, _, must := transferFixture(t)
	api := New(pool, playback.NewSessionManager(1, 1))
	for _, state := range []string{"paused", "playing"} {
		id := uuid.NewString()
		_, err := pool.Exec(ctx, `INSERT INTO playback_session_lifecycle
		 (session_id,frontend,state,seq,user_id,profile_id,media_file_id,requested_media_file_id,started_at,activity_at,updated_at,start_facts)
		 VALUES($1,'native',$2,1,$3,'viewer',$4,$4,now()-interval '1 hour',now()-$5::interval,now(),'{"play_method":"transcode"}')`,
			id, state, user, file, playback.NoProgressSlotGrace+time.Minute)
		must(err)
		start := func(method playback.PlayMethod) (*playback.Session, error) {
			return api.sessions.StartSessionWithFilesContext(ctx, user, "viewer", file, file, method, false)
		}
		if _, err := start(playback.PlayTranscode); !errors.Is(err, playback.ErrTooManyTranscodes) {
			t.Fatalf("%s stalled encoder should keep only its transcode slot: %v", state, err)
		}
		play, err := start(playback.PlayDirect)
		must(err)
		must(api.sessions.StopSession(play.ID))
		_, err = pool.Exec(ctx, `UPDATE playback_session_lifecycle SET activity_at=now() WHERE session_id=$1`, id)
		must(err)
		if _, err := start(playback.PlayDirect); !errors.Is(err, playback.ErrTooManyStreams) {
			t.Fatalf("%s recent progress should reclaim its stream slot: %v", state, err)
		}
		_, err = pool.Exec(ctx, `DELETE FROM playback_session_lifecycle WHERE session_id=$1`, id)
		must(err)
	}
}

func TestReconstructionRespectsOtherReplicaReservationDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, _, _, must := transferFixture(t)
	left, right := playback.NewSessionManager(1, 1), playback.NewSessionManager(1, 1)
	New(pool, left)
	New(pool, right)
	first, err := left.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false)
	must(err)
	clone := *first
	if _, err := right.RegisterReconstructedWithLimits(ctx, &clone); err != nil {
		t.Fatalf("same session counted twice: %v", err)
	}
	third := playback.NewSessionManager(1, 1)
	New(pool, third)
	competing := *first
	competing.ID = uuid.NewString()
	if _, err := third.RegisterReconstructedWithLimits(ctx, &competing); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("reconstruction consumed another screen's slot: %v", err)
	}
}

func TestRejectedReconstructionReturnsProvisionalClaimDB(t *testing.T) {
	ctx := t.Context()
	pool, user, file, _, _, must := transferFixture(t)
	manager := playback.NewSessionManager(1, 1)
	// Match the interval between a local start and its first shared claim.
	local, err := manager.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false)
	must(err)
	New(pool, manager)
	other := *local
	other.ID = uuid.NewString()
	if _, err := manager.RegisterReconstructedWithLimits(ctx, &other); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("reconstruction bypassed the active player: %v", err)
	}
	must(manager.StopSession(local.ID))
	next, err := manager.StartSessionWithFilesContext(ctx, user, "viewer", file, file, playback.PlayDirect, false)
	must(err)
	must(manager.StopSession(next.ID))
}
