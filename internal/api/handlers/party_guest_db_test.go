package handlers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/databasetest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/playback/remote"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// partyGuestTestDB is a database that allows guests.
func partyGuestTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := databasetest.New(t)
	if _, err := pool.Exec(t.Context(), `INSERT INTO server_settings(key,value) VALUES('watch_party.guests_enabled','true')
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// partyGuestWorld is one party: a host who is watching its title, and a guest
// with a seat.
type partyGuestWorld struct {
	t       *testing.T
	pool    *pgxpool.Pool
	rooms   *watchtogether.Service
	plans   *planstore.Postgres
	redis   *miniredis.Miniredis
	file    *models.MediaFile
	guest   watchtogether.GuestPrincipal
	room    string
	login   string
	host    string // the host's playback session
	profile string // the host's profile
	user    int
	limits  playback.SessionLimits
}

func newPartyGuestWorld(t *testing.T, pool *pgxpool.Pool) *partyGuestWorld {
	t.Helper()
	w := &partyGuestWorld{t: t, pool: pool, plans: planstore.NewPostgres(pool), redis: miniredis.RunT(t),
		room: uuid.NewString(), login: uuid.NewString(), host: uuid.NewString(), profile: uuid.NewString()}
	w.rooms = watchtogether.NewService(watchtogether.NewRepository(pool), nil, nil, nil, nil, nil)
	t.Cleanup(w.rooms.Close)
	w.rooms.SetGuestStore(watchtogether.NewGuestStore(pool))
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "host-"+uuid.NewString()).Scan(&w.user); err != nil {
		t.Fatal(err)
	}
	w.file = v3HandlerFixtureFile(t)
	w.file.ID = lifecycleTestFile(t, t.Context(), pool)
	w.exec(`INSERT INTO user_profiles(user_id,id,name) VALUES($1,$2,'Host')`, w.user, w.profile)
	w.exec(`INSERT INTO auth_sessions(id,user_id,expires_at) VALUES($1,$2,now()+interval '1 day')`, w.login, w.user)
	w.exec(`INSERT INTO watch_together_rooms(id,code,join_token,host_user_id,host_profile_id,phase,playback_state,selection_revision,selected_file_id,anchor_position_seconds,anchor_updated_at,runtime)
		VALUES($1,$1,$1,$2,$3,'playing','paused',3,$4,120,now(),jsonb_build_object('selection_revision',3,
		'members',jsonb_build_object($2::int::text||':'||$3::text,jsonb_build_object('session_id',$5::text,'login_session_id',$6::text,'connected',true,'lease_until',now()+interval '1 hour'))))`,
		w.room, w.user, w.profile, w.file.ID, w.host, w.login)
	if err := w.plans.SaveAttempt(t.Context(), playback.AttemptRecordV3{UserID: w.user, ProfileID: w.profile, LoginSessionID: w.login,
		RequestedMediaFileID: w.file.ID, EffectiveMediaFileID: w.file.ID, PlaybackAttemptID: uuid.NewString(), SessionID: w.host,
		CurrentPlanID: "host-plan", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	w.guest = w.addGuest("Ada")
	return w
}

func (w *partyGuestWorld) addGuest(name string) watchtogether.GuestPrincipal {
	w.t.Helper()
	guest := watchtogether.GuestPrincipal{GuestID: uuid.NewString(), RoomID: w.room, DisplayName: name, HostUserID: w.user, HostProfileID: w.profile}
	w.exec(`INSERT INTO watch_together_guests(id,room_id,host_user_id,host_profile_id,invite_hash,expires_at,claimed_at,display_name,pass_hash)
		VALUES($1,$2,$3,$4,$5,now()+interval '1 day',now(),$6,$7)`, guest.GuestID, w.room, w.user, w.profile, []byte("invite-"+guest.GuestID), name, []byte("pass-"+guest.GuestID))
	return guest
}

func (w *partyGuestWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.t.Context(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *partyGuestWorld) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.t.Context(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// server is one API server of the cluster. guests replaces its view of the
// rooms, for a test that has to act between two of a start's steps.
func (w *partyGuestWorld) server(guests watchtogether.PartyGuestAuthority) *PartyGuestPlayback {
	w.t.Helper()
	if guests == nil {
		guests = w.rooms
	}
	h := audioLimitsHandlerV3(w.limits, w.file, w.file)
	sessions := h.sessionMgr.(*playback.SessionManager)
	remote.New(w.pool, sessions)
	h.UseSharedPlanStore(w.plans)
	h.AdminStore = NewPGPlaybackAdminStore(w.pool, nil)
	client := redis.NewClient(&redis.Options{Addr: w.redis.Addr(), MaxRetries: -1, DialTimeout: 200 * time.Millisecond, ReadTimeout: 200 * time.Millisecond, ContextTimeoutEnabled: true})
	w.t.Cleanup(func() { _ = client.Close() })
	h.StreamDeny = playback.NewStreamDeny(client)
	h.JWTSecret = "party-guest-test-secret"
	h.PartyGuests = guests
	return NewPartyGuestPlayback(h, partyHostResolver{})
}

type partyHostResolver struct {
	remoteKbps int
	err        error
}

func (r partyHostResolver) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID, MaxRemoteStreamBitrateKbps: r.remoteKbps}, r.err
}

func partyGuestRequest(attempt string) playback.StartRequestV3 {
	req := v3HandlerStartRequest()
	req.PlaybackAttemptID, req.FileID, req.ProfileID, req.QualityPreference = attempt, 0, "", playback.QualityAutoV3
	return req
}

var partyGuestTestCaller = PlaybackCaller{InstallationID: serviceInstallation, ConnectionDeviceID: "tv", LoginSessionID: "forged"}

// start repeats a start when it is given the same attempt again.
func (w *partyGuestWorld) start(server *PartyGuestPlayback, attempt string) (playback.DecisionResponseV3, error) {
	return server.Start(w.t.Context(), w.guest, partyGuestTestCaller, 3, partyGuestRequest(attempt+"-"+w.room))
}

func (w *partyGuestWorld) mustStart(server *PartyGuestPlayback, attempt string) string {
	w.t.Helper()
	started, err := w.start(server, attempt)
	if err != nil || started.PlaybackPlan == nil {
		w.t.Fatalf("start %s: %v, %+v", attempt, err, started.Terminal)
	}
	server.playback.waitForPlaybackStartSideEffectsV3(w.t.Context(), started.SessionID)
	return started.SessionID
}

// requireLive checks which of the guest's sessions still play. Every other one
// is stopped, denied and closed.
func (w *partyGuestWorld) requireLive(want ...string) {
	w.t.Helper()
	if got := w.count(`SELECT count(*) FROM playback_v3_attempts WHERE profile_id=$1 AND session_id IS NOT NULL AND stopped_at IS NULL`, w.guest.ProfileID()); got != len(want) {
		w.t.Errorf("live attempts = %d, want %d", got, len(want))
	}
	for _, session := range want {
		if _, ok, err := w.rooms.GuestStreamAuthorized(w.t.Context(), session); err != nil || !ok {
			w.t.Errorf("session %s authorized = %t, %v, want it to play", session, ok, err)
		}
	}
	rows, err := w.pool.Query(w.t.Context(), `SELECT session_id::text FROM watch_together_guest_streams
		WHERE guest_id=$1 AND session_id IS NOT NULL AND NOT session_id::text=ANY($2)`, w.guest.GuestID, append([]string{}, want...))
	if err != nil {
		w.t.Fatal(err)
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	for _, session := range ended {
		if !w.redis.Exists(playback.StreamDenyKey(session)) {
			w.t.Errorf("session %s has no deny marker", session)
		}
	}
	if open := w.count(`SELECT count(*) FROM watch_together_guest_streams WHERE guest_id=$1 AND ended_at IS NULL`, w.guest.GuestID); open != len(want) {
		w.t.Errorf("open stream rows = %d, want %d", open, len(want))
	}
}

func requirePlaybackError(t *testing.T, err error, status int, code, reason string) {
	t.Helper()
	failure, ok := errors.AsType[*PlaybackOperationError](err)
	if !ok || failure.Status != status || failure.Code != code || failure.Reason != reason {
		t.Fatalf("error = %+v (%v), want %d %s %q", failure, err, status, code, reason)
	}
}

// partyGuestSteps runs hooks around one server's calls to the rooms.
type partyGuestSteps struct {
	watchtogether.PartyGuestAuthority
	reserved, listing, binding, checking func()
	endSeat                              error
}

func runPartyGuestStep(hook func()) {
	if hook != nil {
		hook()
	}
}

func (s *partyGuestSteps) ReserveGuestStart(ctx context.Context, p watchtogether.GuestPrincipal, attempt string, revision int64) (watchtogether.GuestStream, error) {
	stream, err := s.PartyGuestAuthority.ReserveGuestStart(ctx, p, attempt, revision)
	runPartyGuestStep(s.reserved)
	return stream, err
}

func (s *partyGuestSteps) OpenGuestStreams(ctx context.Context, guest string) ([]watchtogether.GuestStream, error) {
	runPartyGuestStep(s.listing)
	return s.PartyGuestAuthority.OpenGuestStreams(ctx, guest)
}

func (s *partyGuestSteps) BindGuestSession(ctx context.Context, attempt, session string, file int) error {
	runPartyGuestStep(s.binding)
	return s.PartyGuestAuthority.BindGuestSession(ctx, attempt, session, file)
}

func (s *partyGuestSteps) GuestStreamAuthorized(ctx context.Context, session string) (watchtogether.GuestStream, bool, error) {
	runPartyGuestStep(s.checking)
	return s.PartyGuestAuthority.GuestStreamAuthorized(ctx, session)
}

func (s *partyGuestSteps) EndGuestBySession(ctx context.Context, session, reason string) (bool, error) {
	if s.endSeat != nil {
		return false, s.endSeat
	}
	return s.PartyGuestAuthority.EndGuestBySession(ctx, session, reason)
}

func TestPartyGuestStartDB(t *testing.T) {
	pool := partyGuestTestDB(t)
	run := func(name string, test func(*testing.T, *partyGuestWorld)) {
		t.Run(name, func(t *testing.T) { test(t, newPartyGuestWorld(t, pool)) })
	}

	run("the party decides what plays", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		req := partyGuestRequest("attempt-overrides")
		position, audio := 900.0, 0
		req.FileID, req.ProfileID, req.StartPosition, req.AudioTrackIndex = 1, w.profile, &position, &audio
		req.QualityPreference, req.AllowAlternateVersions = "original", new(true)
		req.ProgressPersistence, req.MediaTransport = playback.ProgressPersistenceServerV3, "direct"
		req.WatchPartyPreparation = &playback.WatchPartyPreparationV3{RoomID: w.room, TransitionID: "next"}
		started, err := server.Start(t.Context(), w.guest, partyGuestTestCaller, 3, req)
		if err != nil || started.PlaybackPlan == nil {
			t.Fatalf("start: %v, %+v", err, started.Terminal)
		}
		record, err := w.plans.GetAttempt(t.Context(), started.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		got := record.NormalizedRequest
		if record.UserID != w.user || record.ProfileID != w.guest.ProfileID() || record.LoginSessionID != "" ||
			record.RequestedMediaFileID != w.file.ID || got.StartPosition == nil || *got.StartPosition != 120 ||
			got.QualityPreference != playback.QualityAutoV3 || got.AllowsAlternateVersions() || got.MediaTransport != "" ||
			got.ProgressPersistence != playback.ProgressPersistenceClientV3 || got.WatchPartyPreparation != nil ||
			got.AudioTrackIndex == nil {
			t.Fatalf("saved attempt %+v with request %+v", record, got)
		}
		w.requireLive(started.SessionID)
	})

	run("no access, no start", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		server.resolver = partyHostResolver{err: errors.New("connection refused")}
		_, err := w.start(server, "attempt-no-scope")
		requirePlaybackError(t, err, 503, "dependency_unavailable", "")
		server = w.server(nil)
		server.playback.StreamDeny = nil
		_, err = w.start(server, "attempt-no-deny")
		requirePlaybackError(t, err, 503, "dependency_unavailable", "")
		if saved := w.count(`SELECT count(*) FROM playback_v3_attempts WHERE profile_id=$1`, w.guest.ProfileID()); saved != 0 {
			t.Fatalf("%d attempts were saved", saved)
		}
	})

	run("the host's remote bitrate limit holds for a remote guest", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		server.resolver = partyHostResolver{remoteKbps: 2_000}
		for address, plays := range map[string]bool{"203.0.113.7": false, "192.168.1.20": true} {
			ctx := clientip.SetContext(t.Context(), address)
			answer, err := server.Start(ctx, w.guest, partyGuestTestCaller, 3, partyGuestRequest("attempt-"+address+w.room))
			if err != nil || (answer.PlaybackPlan != nil) != plays {
				t.Errorf("start from %s: %v, %+v, want a plan %t", address, err, answer, plays)
			}
		}
	})

	run("the host's stream limit counts guests", func(t *testing.T, w *partyGuestWorld) {
		w.limits = playback.SessionLimits{MaxStreams: 2}
		w.requireLive(w.mustStart(w.server(nil), "attempt-first-guest"))
		w.guest = w.addGuest("Grace")
		refused, err := w.start(w.server(nil), "attempt-second-guest")
		if err != nil || refused.Terminal == nil {
			t.Fatalf("second guest: %v, %+v, want the host's stream limit", err, refused)
		}
		w.requireLive()
	})

	run("two guests race for the host's last stream", func(t *testing.T, w *partyGuestWorld) {
		w.limits = playback.SessionLimits{MaxStreams: 2}
		// Both have done everything a start does before admission.
		var ready sync.WaitGroup
		ready.Add(2)
		type result struct {
			answer playback.DecisionResponseV3
			err    error
		}
		results := make(chan result, 2)
		for _, guest := range []watchtogether.GuestPrincipal{w.guest, w.addGuest("Grace")} {
			server := w.server(&partyGuestSteps{PartyGuestAuthority: w.rooms, listing: sync.OnceFunc(func() { ready.Done(); ready.Wait() })})
			go func() {
				answer, err := server.Start(t.Context(), guest, partyGuestTestCaller, 3, partyGuestRequest("attempt-"+guest.GuestID))
				results <- result{answer, err}
			}()
		}
		var plays, refused int
		for range 2 {
			got := <-results
			switch {
			case got.err != nil:
				t.Errorf("start: %v", got.err)
			case got.answer.PlaybackPlan != nil:
				plays++
			case got.answer.Terminal != nil && got.answer.Terminal.Reason == "stream_limit_reached":
				refused++
			default:
				t.Errorf("start: %+v", got.answer.Terminal)
			}
		}
		if plays != 1 || refused != 1 {
			t.Errorf("%d guests play and %d are refused, want one of each", plays, refused)
		}
		if live := w.count(`SELECT count(*) FROM playback_v3_attempts WHERE user_id=$1 AND session_id IS NOT NULL AND stopped_at IS NULL`, w.user); live != 2 {
			t.Errorf("%d live streams on the host's account, want 2", live)
		}
	})

	run("the host's transcode limit counts guests", func(t *testing.T, w *partyGuestWorld) {
		w.limits = playback.SessionLimits{MaxTranscodes: 1}
		w.file.CodecVideo = "hevc"
		w.file.VideoTracks[0].Codec, w.file.VideoTracks[0].Profile, w.file.VideoTracks[0].Level = "hevc", "main", 120
		start := func(attempt string) playback.DecisionResponseV3 {
			t.Helper()
			req := partyGuestRequest(attempt + "-" + w.room)
			req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
				Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"}, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
			}
			server := w.server(nil)
			server.playback.PlaybackConfig = playbackTestConfig(writePlaybackTestFFmpegSleep(t, "30"), t.TempDir())
			presetLocalRegistryV3(server.playback, playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
				{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
				{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
			}))
			answer, err := server.Start(t.Context(), w.guest, partyGuestTestCaller, 3, req)
			if err != nil {
				t.Fatal(err)
			}
			return answer
		}
		w.exec(`UPDATE playback_v3_attempts SET frozen_recipe='{"play_method":"transcode"}' WHERE session_id=$1`, w.host)
		if answer := start("attempt-host-transcodes"); answer.Terminal == nil || answer.Terminal.Reason != "transcode_limit_reached" {
			t.Fatalf("while the host transcodes: %+v %+v", answer.PlaybackPlan, answer.Terminal)
		}
		w.requireLive()
		w.exec(`UPDATE playback_v3_attempts SET frozen_recipe='{"play_method":"direct"}' WHERE session_id=$1`, w.host)
		if answer := start("attempt-host-direct"); answer.PlaybackPlan == nil {
			t.Fatalf("while the host plays directly: %+v", answer.Terminal)
		}
	})

	run("a repeat gets the same answer", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		started, err := w.start(server, "attempt-repeated")
		if err != nil || started.PlaybackPlan == nil {
			t.Fatal(err)
		}
		w.exec(`UPDATE watch_together_rooms SET anchor_position_seconds=1800 WHERE id=$1`, w.room)
		again, err := w.start(server, "attempt-repeated")
		if err != nil || again.SessionID != started.SessionID || again.PlaybackPlan == nil || again.PlaybackPlan.PlanID != started.PlaybackPlan.PlanID {
			t.Fatalf("repeat: %v, %+v, want session %s", err, again, started.SessionID)
		}
		w.exec(`UPDATE watch_together_rooms SET selection_revision=4 WHERE id=$1`, w.room)
		_, err = w.start(server, "attempt-repeated")
		requirePlaybackError(t, err, 410, "playback_session_ended", "watch_party")
		_, err = w.start(server, "attempt-old-selection")
		requirePlaybackError(t, err, 409, "watch_party_guest_not_ready", "")
		if _, ok, _ := w.rooms.GuestStreamAuthorized(t.Context(), started.SessionID); ok {
			t.Fatal("the title the party left is still authorized")
		}
	})

	run("a seat that ended", func(t *testing.T, w *partyGuestWorld) {
		w.exec(`UPDATE watch_together_guests SET ended_at=now(),end_reason='removed' WHERE id=$1`, w.guest.GuestID)
		_, err := w.start(w.server(nil), "attempt-removed")
		requirePlaybackError(t, err, 410, "watch_party_guest_ended", "removed")
	})

	run("a guest's many starts leave slots for others", func(t *testing.T, w *partyGuestWorld) {
		unlock, err := w.plans.AcquireSessionLock(t.Context(), partyGuestLockID(w.guest.GuestID))
		if err != nil {
			t.Fatal(err)
		}
		server := w.server(nil)
		const starts = maxConcurrentReplansV3 + 1
		results := make(chan error, starts)
		for i := range starts {
			go func() { _, err := w.start(server, fmt.Sprintf("attempt-%d", i)); results <- err }()
		}
		refused, timeout := 0, time.After(5*time.Second)
		for refused < starts-1 {
			select {
			case err := <-results:
				requirePlaybackError(t, err, 503, "dependency_unavailable", "")
				refused++
				continue
			case <-timeout:
				t.Errorf("%d of %d starts were refused at once, want all but one", refused, starts)
			}
			break
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		release, err := server.playback.acquireReplanSlotV3(ctx)
		if err != nil {
			t.Errorf("another viewer's replan gets no slot: %v", err)
		} else {
			release()
		}
		unlock()
		for range starts - refused {
			err = <-results
		}
		if err != nil {
			t.Errorf("the start that waited: %v", err)
		}
		w.mustStart(server, "attempt-afterwards")
	})

	run("a guest's many replans leave slots for others", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		started, err := w.start(server, "attempt-replanned")
		if err != nil || started.PlaybackPlan == nil {
			t.Fatalf("start: %v, %+v", err, started.Terminal)
		}
		server.playback.waitForPlaybackStartSideEffectsV3(t.Context(), started.SessionID)
		replan := func(id string, plan *playback.PlanV3) (playback.DecisionResponseV3, error) {
			start := partyGuestRequest("attempt-replanned-" + w.room)
			return server.Replan(t.Context(), w.guest, partyGuestTestCaller, started.SessionID, PlaybackReplanCommand{Request: playback.ReplanRequestV3{
				ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationTrackChangeV3,
				PlaybackAttemptID: start.PlaybackAttemptID, ReplanRequestID: "replan-request-" + id,
				FailedPlanID: plan.PlanID, PlanAttemptID: "plan-attempt-" + id, PlanAttemptKey: plan.PlanAttemptKey,
				AttemptCount: 1, PositionSeconds: 12, SelectedTracks: plan.SelectedTracks,
				Capabilities: start.Capabilities, ClientPlaybackContext: start.ClientPlaybackContext,
			}})
		}
		unlock, err := w.plans.AcquireSessionLock(t.Context(), started.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		type answer struct {
			response playback.DecisionResponseV3
			err      error
		}
		const replans = maxConcurrentReplansV3 + 2
		results := make(chan answer, replans)
		for i := range replans {
			go func() {
				response, err := replan(fmt.Sprintf("many-%d", i), started.PlaybackPlan)
				results <- answer{response, err}
			}()
		}
		// One runs and one waits for it.
		refused, timeout := 0, time.After(5*time.Second)
		for refused < replans-2 {
			select {
			case got := <-results:
				requirePlaybackError(t, got.err, 503, "dependency_unavailable", "")
				refused++
				continue
			case <-timeout:
				t.Errorf("%d of %d replans were refused at once, want all but two", refused, replans)
			}
			break
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		release, err := server.playback.acquireReplanSlotV3(ctx)
		if err != nil {
			t.Errorf("another viewer's replan gets no slot: %v", err)
		} else {
			release()
		}
		unlock()
		current := started.PlaybackPlan
		for range replans - refused {
			got := <-results
			if got.err != nil || got.response.PlaybackPlan == nil {
				t.Fatalf("a replan that ran or waited: %v, %+v", got.err, got.response.Terminal)
			}
			current = got.response.PlaybackPlan
		}
		if again, err := replan("afterwards", current); err != nil || again.PlaybackPlan == nil {
			t.Errorf("the next replan: %v, %+v", err, again.Terminal)
		}
	})

	// The two minutes a guest plays on without the host are for a stream that has
	// started.
	for name, leave := range map[string]string{
		"stops watching": `UPDATE playback_v3_attempts SET stopped_at=now() WHERE session_id=(SELECT (m.value->>'session_id')::uuid
			FROM watch_together_rooms r, jsonb_each(r.runtime->'members') m WHERE r.id=$1)`,
		"disconnects": `UPDATE watch_together_rooms SET runtime=jsonb_set(runtime,ARRAY['members',host_user_id||':'||host_profile_id,'connected'],'false') WHERE id=$1`,
		"is lost with their server": `UPDATE watch_together_rooms SET runtime=jsonb_set(runtime,ARRAY['members',host_user_id||':'||host_profile_id,'lease_until'],
			to_jsonb(now()-interval '1 second')) WHERE id=$1`,
	} {
		run("the host "+name+" before a start is repeated", func(t *testing.T, w *partyGuestWorld) {
			if _, err := w.rooms.ReserveGuestStart(t.Context(), w.guest, "attempt-reserved-"+w.room, 3); err != nil {
				t.Fatal(err)
			}
			w.exec(leave, w.room)
			_, err := w.start(w.server(nil), "attempt-reserved")
			requirePlaybackError(t, err, 410, "playback_session_ended", "watch_party")
		})
		run("the host "+name+" during a start", func(t *testing.T, w *partyGuestWorld) {
			_, err := w.start(w.server(&partyGuestSteps{PartyGuestAuthority: w.rooms, binding: func() { w.exec(leave, w.room) }}), "attempt-late")
			requirePlaybackError(t, err, 410, "playback_session_ended", "watch_party")
			if saved := w.count(`SELECT count(*) FROM playback_v3_attempts WHERE profile_id=$1`, w.guest.ProfileID()); saved != 0 {
				t.Errorf("%d attempts were saved", saved)
			}
		})
		run("the host "+name+" after a start", func(t *testing.T, w *partyGuestWorld) {
			session := w.mustStart(w.server(nil), "attempt-running")
			w.exec(leave, w.room)
			w.requireLive(session)
		})
	}

	// The host's account has one stream left for the guest in all of these.
	run("a server that died after the start", func(t *testing.T, w *partyGuestWorld) {
		w.limits = playback.SessionLimits{MaxStreams: 2}
		w.requireLive(w.mustStart(w.server(nil), "attempt-dead-server"))
		w.requireLive(w.mustStart(w.server(nil), "attempt-next-server"))
	})

	run("an older start resumes after a newer one", func(t *testing.T, w *partyGuestWorld) {
		w.limits = playback.SessionLimits{MaxStreams: 2}
		reserved, resume := make(chan struct{}), make(chan struct{})
		older := w.server(&partyGuestSteps{PartyGuestAuthority: w.rooms, reserved: sync.OnceFunc(func() { close(reserved); <-resume })})
		result := make(chan error, 1)
		go func() { _, err := w.start(older, "attempt-older"); result <- err }()
		<-reserved
		newer := w.mustStart(w.server(nil), "attempt-newer")
		close(resume)
		requirePlaybackError(t, <-result, 410, "playback_session_ended", "watch_party")
		w.requireLive(newer)
		if saved := w.count(`SELECT count(*) FROM playback_v3_attempts WHERE profile_id=$1`, w.guest.ProfileID()); saved != 1 {
			t.Fatalf("%d attempts were saved, want only the newer start's", saved)
		}
	})

	// The older start holds the guest's lock when the newer one is reserved.
	for name, at := range map[string]func(*partyGuestSteps, func()){
		"before its cleanup":             func(s *partyGuestSteps, hook func()) { s.listing = hook },
		"before its attempt is saved":    func(s *partyGuestSteps, hook func()) { s.binding = hook },
		"after its attempt was accepted": func(s *partyGuestSteps, hook func()) { s.checking = hook },
	} {
		run("a newer start arrives "+name, func(t *testing.T, w *partyGuestWorld) {
			w.limits = playback.SessionLimits{MaxStreams: 2}
			paused, resume := make(chan struct{}), make(chan struct{})
			proceed := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(proceed)
			steps := &partyGuestSteps{PartyGuestAuthority: w.rooms}
			at(steps, sync.OnceFunc(func() { close(paused); <-resume }))
			older := w.server(steps)
			result := make(chan error, 1)
			go func() { _, err := w.start(older, "attempt-older"); result <- err }()
			select {
			case <-paused:
			case err := <-result:
				t.Fatalf("the older start ended before the newer one came: %v", err)
			}
			newer := w.server(&partyGuestSteps{PartyGuestAuthority: w.rooms, reserved: proceed})
			session := w.mustStart(newer, "attempt-newer")
			requirePlaybackError(t, <-result, 410, "playback_session_ended", "watch_party")
			w.requireLive(session)
		})
	}
}
