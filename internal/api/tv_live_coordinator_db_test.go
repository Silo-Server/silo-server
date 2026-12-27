package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Two listeners and pools share just the installation database. One viewer
// moves between them. The real session, HLS and admin routes must agree on
// a single ingest, session, access decision and stop. Migrating an isolated
// database and starting both routers can take several seconds.
func TestLiveTVAcrossReplicasDB(t *testing.T) {
	dsn := dbtest.Own(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &liveRoute{t: t, pool: pool, settings: serversettings.NewServerSettingsRepo(pool)}
	cfg := f.seedAccount()
	sourceID := f.seedChannel(true)
	registered := liveTVParts
	f.useParts(sourceID)
	for _, part := range registered {
		if part.Name == "delivery" || part.Name == "guide" {
			registerLiveTVPart(part)
		}
	}
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	_, loopback, err := net.ParseCIDR("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	replica := func(name string) (*deliveryRoute, *liveTV) {
		db, err := pgxpool.New(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		viewer := *f
		viewer.playback = playback.NewSessionManager(0, 0)
		activity := &recordedActivityLog{}
		server := serveLiveTestAPI(t, Dependencies{Config: cfg, DB: db, SecretCipher: cipher,
			ClientIPResolver: clientip.NewResolver([]*net.IPNet{loopback}), NodeID: name, PublicURL: "https://silo.example.test",
			UserStoreProvider: pgstore.NewPostgresProvider(db), SessionMgr: viewer.playback, ActivityLogWriter: activity}, true)
		viewer.url = server.URL
		return &deliveryRoute{liveRoute: &viewer, activity: activity, client: server.Client()}, liveTVOfProcess
	}
	first, owner := replica("first")
	var started, again apiv2.TVLiveSession
	if status := first.start("tv", "one", &started); status != http.StatusCreated {
		t.Fatalf("tune on owner: %d", status)
	}
	second, peer := replica("second")
	if !first.offered() || !second.offered() || !second.lists() {
		t.Fatal("a replica omitted live TV")
	}
	if status := second.start("tv", "one", &again); status != http.StatusCreated || again.ID != started.ID {
		t.Fatalf("attempt replay on follower: %d, same session %t", status, again.ID == started.ID)
	}
	if _, err := second.playback.StartSessionWithContext(t.Context(), f.userID, f.profile, 1, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("library playback on the follower missed a live session: %v", err)
	}
	if len(owner.Hub.Ingests()) != 1 || len(peer.Hub.Ingests()) != 0 {
		t.Fatal("the two listeners opened independent feeds")
	}
	if status := second.start("phone", "two", nil); status != http.StatusConflict {
		t.Fatalf("second player past the shared account limit: %d", status)
	}
	segment := first.segmentOf(started.MasterURL)
	if got := second.get(http.MethodGet, segment, "Range", "bytes=2-"); got.status != http.StatusPartialContent || got.body != "ta" {
		t.Fatalf("forwarded segment range: %d %q", got.status, got.body)
	}
	sessionPath := "/tv/sessions/" + string(started.ID)
	if status := second.call(http.MethodPost, sessionPath+"/heartbeat", `{"is_paused":false}`, nil); status != http.StatusOK {
		t.Fatalf("heartbeat on second replica: %d", status)
	}
	admin := *second.liveRoute
	admin.token, admin.profile = f.adminToken(), ""
	var streams apiv2.AdminTVStreams
	if status := admin.call(http.MethodGet, "/admin/tv/streams", "", &streams); status != http.StatusOK || len(streams.Ingests) != 1 || len(streams.Viewers) != 1 {
		t.Fatalf("shared admin streams: %d, %d ingests, %d viewers", status, len(streams.Ingests), len(streams.Viewers))
	}
	checkForwardedAudit(t, second, admin.token)
	if status := admin.call(http.MethodPost, "/admin/tv/streams/"+string(streams.Ingests[0].ID)+"/stop", "", nil); status != http.StatusNoContent {
		t.Fatalf("admin stop on second replica: %d", status)
	}
	if got := first.get(http.MethodGet, segment); got.status != http.StatusGone {
		t.Fatalf("segment after admin stop: %d", got.status)
	}
	next := second.startSession("phone")
	if status := second.call(http.MethodDelete, "/tv/sessions/"+string(next.ID), "", nil); status != http.StatusNoContent {
		t.Fatalf("viewer stop on second replica: %d", status)
	}
	next = first.startSession("phone")
	peer.EndUser(t.Context(), f.userID)
	var ended apiv2.TVLiveSession
	if status := first.call(http.MethodGet, "/tv/sessions/"+string(next.ID), "", &ended); status != http.StatusOK || ended.EndReason != string(livetv.EndSignedOut) {
		t.Fatalf("remote sign-out: %d %q", status, ended.EndReason)
	}
	checkMixedPlaybackLimit(t, first, second)

	// A replica whose own TV storage is unavailable still counts the other
	// listeners' streams, one of which plays now, and reaches their owner.
	registerLiveTVPart(unavailableStorage)
	failed, _ := replica("failed")
	if _, err := failed.playback.StartSessionWithContext(t.Context(), f.userID, f.profile, 1, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("library admission after failed TV startup: %v", err)
	}
	admin = *failed.liveRoute
	admin.token, admin.profile = f.adminToken(), ""
	if status := admin.call(http.MethodGet, "/admin/tv/streams", "", nil); status != http.StatusOK {
		t.Fatalf("admin streams through a replica that cannot play live TV: %d", status)
	}
}

var unavailableStorage = liveTVPart{Name: "unavailable storage", Start: func(context.Context, *liveTV) error {
	return errors.New("scratch unavailable")
}}

// A live TV part that does not start, as with a scratch directory the server
// may not use, takes only the playing of live channels with it. Library
// playback of a limited account goes on. So does administration, except
// where another server may be the one to play: a server with peers that
// finds none of them holding live TV says what is wrong with itself.
func TestAFailedLivePartStopsOnlyLiveChannelsDB(t *testing.T) {
	for name, tc := range map[string]struct {
		peers, live bool
		admin       int
	}{
		"alone":                         {live: true, admin: http.StatusOK},
		"with peers":                    {peers: true, live: true, admin: http.StatusServiceUnavailable},
		"with peers, live channels off": {peers: true, admin: http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
			f := newLiveRouteWith(t, tc.live, tc.peers, unavailableStorage)
			if f.offered() {
				t.Fatal("live channels are offered")
			}
			if _, err := f.playback.StartSessionWithContext(t.Context(), f.userID, f.profile, 1, playback.PlayDirect, false); err != nil {
				t.Fatalf("library playback: %v", err)
			}
			admin := *f
			admin.token, admin.profile = f.adminToken(), ""
			var answer struct{ Detail string }
			if status := admin.call(http.MethodGet, "/admin/tv/streams", "", &answer); status != tc.admin ||
				strings.Contains(answer.Detail, unavailableStorage.Name) != (tc.admin != http.StatusOK) {
				t.Fatalf("administration: %d %q, want %d", status, answer.Detail, tc.admin)
			}
		})
	}
}

// While live channels are off a server holds no lease and registers nowhere,
// and a sign-out finds nothing to end. An administrator's request takes the
// lease, and so does turning live channels on, here or on another server
// that says so.
func TestTheLiveLeaseRestsWhileLiveChannelsAreOffDB(t *testing.T) {
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newLiveRouteWith(t, false, true)
	rows := func() (n int) {
		if err := f.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM tv_live_coordinator) + (SELECT count(*) FROM tv_live_peers)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	core := liveTVOfProcess
	if n := rows(); n != 0 || !core.coordinator.resting.Load() {
		t.Fatalf("%d rows of the lease with live channels off, resting %t", n, core.coordinator.resting.Load())
	}
	if err := core.endFor(t.Context(), livetv.SessionFilter{UserID: f.userID}, livetv.EndSignedOut); err != nil {
		t.Fatalf("a sign-out: %v", err)
	}
	admin := *f
	admin.token, admin.profile = f.adminToken(), ""
	if status := admin.call(http.MethodGet, "/admin/tv/streams", "", nil); status != http.StatusOK || rows() != 2 {
		t.Fatalf("an administrator's request: %d, %d rows of the lease; want one of the lease and one of the peer", status, rows())
	}
	// Once no request has needed it for long enough, it rests again.
	core.coordinator.needed.Store(0)
	core.coordinator.nudge()
	f.eventually("the lease let go", func() bool { return core.coordinator.resting.Load() && rows() == 0 })

	// Another server turned live channels on: the table changed, and its cue
	// arrives long before this server would read the table by itself.
	if err := f.settings.SetMany(t.Context(), map[string]string{tv.SettingEnabled: "true", tv.SettingLiveEnabled: "true"}); err != nil {
		t.Fatal(err)
	}
	cue, _ := json.Marshal(tv.Cue{Everyone: true})
	if err := f.hub.Publish(t.Context(), evt.Envelope{Channel: evt.ChannelTV, Event: tv.EventGuideChanged, Data: cue, SourceID: "another server"}); err != nil {
		t.Fatal(err)
	}
	f.eventually("the lease held and the channel listed", func() bool { return core.ownsLease() && f.lists() })
}

// The owner writes the audit row of a change that an administrator made
// through its peer, with the address the administrator has and the id of the
// request the peer recorded.
func checkForwardedAudit(t *testing.T, peer *deliveryRoute, token string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, peer.url+"/api/v2/admin/tv/guide-sources", strings.NewReader(`{"name":"Guide","file":"guide.xml"}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json", "X-Forwarded-For": "203.0.113.9"} {
		request.Header.Set(name, value)
	}
	response, err := peer.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("a guide source made through the peer: %d", response.StatusCode)
	}
	var node, address, id string
	if err := peer.pool.QueryRow(t.Context(), `SELECT node_id, host(client_ip), request_id FROM activity_log WHERE action = $1`,
		auditmutation.ActionTVGuideSourceCreated).Scan(&node, &address, &id); err != nil {
		t.Fatal(err)
	}
	if node != "first" || address != "203.0.113.9" || id != response.Header.Get("X-Request-ID") {
		t.Fatalf("audited on %s from %s as %s; want the owner's row to name the administrator's request %s", node, address, id, response.Header.Get("X-Request-ID"))
	}
}

// Requests that come while the lease is being taken from rest, or let go into
// it, wait for the lease as the first one does: none is told that no server
// holds live TV, and live channels stay ready meanwhile.
func TestParallelRequestsWaitForTheRestingLeaseDB(t *testing.T) {
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newLiveRouteWith(t, false, false)
	core, token := liveTVOfProcess, f.adminToken()
	if !core.coordinator.resting.Load() {
		t.Fatal("the lease does not rest with live channels off")
	}
	statuses := make(chan int, 8)
	ask := func(n int) {
		for range n {
			go func() {
				request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/api/v2/admin/tv/streams", nil)
				request.Header.Set("Authorization", "Bearer "+token)
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					statuses <- 0
					return
				}
				_ = response.Body.Close()
				statuses <- response.StatusCode
			}()
		}
	}
	// Each change of the lease is held at its write while the requests come.
	for _, step := range []struct {
		name   string
		change func()
		asked  int // the requests change makes
	}{
		{"taken from rest", func() { ask(1) }, 1},
		{"let go", func() { core.coordinator.needed.Store(0); core.coordinator.nudge() }, 0},
	} {
		stall, err := f.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stall.Rollback(context.Background()) })
		if _, err := stall.Exec(t.Context(), `LOCK TABLE tv_live_coordinator IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		step.change()
		f.eventually("the lease "+step.name, func() (waiting bool) {
			err := f.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks
				WHERE relation = 'tv_live_coordinator'::regclass AND NOT granted)`).Scan(&waiting)
			return err == nil && waiting
		})
		if !core.ready() {
			t.Errorf("%s: live channels are not ready meanwhile", step.name)
		}
		ask(6)
		select {
		case status := <-statuses:
			t.Errorf("%s: a request was answered %d before the lease was", step.name, status)
			statuses <- status
		case <-time.After(200 * time.Millisecond):
			// None was: the absence of an answer is what is checked.
		}
		if err := stall.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 6 + step.asked {
			if status := <-statuses; status != http.StatusOK {
				t.Errorf("%s: a request answered %d, want 200", step.name, status)
			}
		}
	}
}

// Both servers must see a reservation before admitting another stream,
// regardless of which request arrives first.
func checkMixedPlaybackLimit(t *testing.T, owner, peer *deliveryRoute) {
	t.Helper()
	library := func() (*playback.Session, error) {
		return peer.playback.StartSessionWithContext(t.Context(), peer.userID, peer.profile, 1, playback.PlayDirect, false)
	}
	// A lost replica can still be playing. No live channel starts on the
	// assumption that it plays nothing until its registration has expired.
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	owner.exec(`INSERT INTO tv_live_peers(owner_id,peer_url,expires_at) VALUES ('unavailable',$1,clock_timestamp() + interval '30 seconds')`, unavailable.URL)
	if status := owner.start("tv", "lost-peer", nil); status != http.StatusServiceUnavailable {
		t.Fatalf("live admission while a peer cannot count: %d", status)
	}
	// Library playback goes on all the same, on the server's own count.
	playing, err := library()
	if err != nil {
		t.Fatalf("library playback while a peer cannot count: %v", err)
	}
	owner.exec(`UPDATE tv_live_peers SET expires_at=clock_timestamp() WHERE owner_id='unavailable'`)
	if status := owner.start("tv", "while-playing", nil); status != http.StatusConflict {
		t.Fatalf("live admission missed the follower's library session: %d", status)
	}
	if err := peer.playback.StopSession(playing.ID); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		<-started
		_, err := library()
		result <- err
	}()
	close(started)
	status := owner.start("tv", "racing", nil)
	err = <-result
	liveWon := status == http.StatusCreated && errors.Is(err, playback.ErrTooManyStreams)
	libraryWon := status == http.StatusConflict && err == nil
	if !liveWon && !libraryWon {
		t.Fatalf("one shared slot for simultaneous starts: live HTTP %d, library %v", status, err)
	}
}

// A lease row nobody can write for longer than a renewal waits, as a stalled
// disk makes it, stops nothing: the session plays on, the channel stays in
// the lineup and new starts are admitted, and once the database answers the
// lease is renewed. The stall is held past two attempts of the lease worker,
// which accounts for most of the runtime.
func TestASlowLeaseWriteStopsNobodyDB(t *testing.T) {
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newLiveRoute(t, true)
	f.eventually("the channel listed", f.lists)
	var session apiv2.TVLiveSession
	if status := f.start("tv", "before", &session); status != http.StatusCreated {
		t.Fatalf("start: %d", status)
	}
	stall, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stall.Rollback(context.Background()) }()
	if _, err := stall.Exec(t.Context(), `SELECT 1 FROM tv_live_coordinator FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	coordinator := liveTVOfProcess.coordinator
	held := coordinator.current().until
	for began := time.Now(); time.Since(began) < liveLeaseRefresh+2*liveLeaseTimeout; {
		var got apiv2.TVLiveSession
		f.call(http.MethodPost, "/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`, &got)
		if got.State != "ready" || !f.lists() || !f.offered() {
			t.Fatalf("%.1f s into the stall: session %+v, listed %t, offered %t", time.Since(began).Seconds(), got, f.lists(), f.offered())
		}
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // samples what viewers see while the database is stalled.
	}
	if coordinator.current().until.After(held) {
		t.Fatal("the stalled lease was renewed: the test stalled nothing")
	}
	if next := f.mustTune(f.channelID, "tv", string(session.ID)); next.status != http.StatusCreated {
		t.Fatalf("a start during the stall: %d %+v", next.status, next.problem)
	}
	if err := stall.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.eventually("the lease renewed", func() bool { return coordinator.current().until.After(held) })
}

// While no server holds the lease, as for up to liveLeaseTTL after a crash,
// a profile whose channels are all live may not use TV. Every connection is
// told to look again once a server holds it.
func TestLiveChannelsComingBackIsToldDB(t *testing.T) {
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newLiveRoute(t, true)
	allowed := func() bool {
		var capabilities apiv2.TVCapabilities
		if status := f.call(http.MethodGet, "/tv/capabilities", "", &capabilities); status != http.StatusOK || capabilities.Allowed == nil {
			t.Fatalf("capability: %d, %+v", status, capabilities)
		}
		return *capabilities.Allowed
	}
	f.eventually("Live TV allowed", allowed)
	f.exec("UPDATE tv_live_coordinator SET owner_id='another', expires_at=clock_timestamp() + interval '1 hour'")
	liveTVOfProcess.coordinator.nudge()
	f.eventually("Live TV not allowed", func() bool { return !allowed() })
	for len(f.envelopes) > 0 {
		<-f.envelopes
	}
	f.exec("UPDATE tv_live_coordinator SET expires_at=clock_timestamp()")
	liveTVOfProcess.coordinator.nudge()
	f.eventually("Live TV allowed again", allowed)
	told := func() bool {
		for len(f.envelopes) > 0 {
			var cue tv.Cue
			if e := <-f.envelopes; e.Event == tv.EventGuideChanged && json.Unmarshal(e.Data, &cue) == nil && cue.Everyone {
				return true
			}
		}
		return false
	}
	f.eventually("the cue to look again", told)

	// A server that stalls past its own deadline had no renewal fail first.
	coordinator := liveTVOfProcess.coordinator
	expired := *coordinator.owner.Load()
	expired.until = time.Now()
	coordinator.owner.Store(&expired)
	coordinator.nudge()
	f.eventually("the cue to look again after a stall", told)
}

// A process that cannot renew its lease must close its feeds before another
// API can claim them: at its own deadline, or at once when the lease names
// another server. Exercise the same refresh used at boot and by the lease
// worker without waiting for a wall clock expiry. Creating the isolated lease
// database accounts for most of the runtime.
func TestLiveTVLeaseLossStopsIngestDB(t *testing.T) {
	dsn := dbtest.Own(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &liveRoute{t: t, pool: pool, settings: serversettings.NewServerSettingsRepo(pool)}
	cfg := f.seedAccount()
	sourceID := f.seedChannel(true)
	f.useParts(sourceID)
	t.Setenv("SILO_PEER_URL", "")
	newCore := func() *liveTV {
		db, err := pgxpool.New(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{Config: cfg, DB: db}, tv.NewSettingsReader(f.settings), nil, nil)
		t.Cleanup(func() { _ = core.hubPart.hub.Close(context.Background()) })
		return core
	}
	owner, other := newCore(), newCore()
	ctx := t.Context()
	if err := owner.coordinator.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if id := owner.hubPart.installation.Load(); id == nil || *id == "" {
		t.Fatal("claimed the lease without loading the installation")
	}
	req := livetv.JoinRequest{SessionID: "player", ChannelID: f.channelID, SourceID: sourceID}
	if _, err := owner.Hub.Join(ctx, req); err != nil {
		t.Fatal(err)
	}
	refused := other.coordinator.refresh(ctx)
	if refused == nil || other.coordinator.current() != nil {
		t.Fatal("a second unconfigured process assumed ownership")
	}
	// It may be this very server after a crash, so the refusal says when the
	// lease is free, and it is asked for then rather than every second.
	if held, ok := errors.AsType[*liveLeaseHeldError](refused); !ok || !held.alone || held.left <= liveLeaseRefresh ||
		other.coordinator.nextRefresh(refused) != liveLeaseRefresh {
		t.Fatalf("refused with %v, tried again after %v", refused, other.coordinator.nextRefresh(refused))
	}
	owner.hubPart.db.Close()
	if err := owner.coordinator.refresh(ctx); err == nil || owner.coordinator.current() == nil || len(owner.Hub.Ingests()) != 1 {
		t.Fatalf("a failed renewal with the lease still good: %v, %d ingests", err, len(owner.Hub.Ingests()))
	}
	expired := *owner.coordinator.owner.Load()
	expired.until = time.Now()
	owner.coordinator.owner.Store(&expired)
	if wait := owner.coordinator.nextRefresh(livetv.ErrCoordination); wait != 0 {
		t.Fatalf("the deadline is looked at %v late", wait)
	}
	if err := owner.coordinator.refresh(ctx); err == nil || owner.coordinator.current() != nil || len(owner.Hub.Ingests()) != 0 {
		t.Fatal("the feed was kept open past the server's own deadline")
	}
	if _, err := owner.Hub.Join(ctx, req); !errors.Is(err, livetv.ErrCoordination) {
		t.Fatalf("admitted after lease loss: %v", err)
	}
	if err := other.coordinator.refresh(ctx); err == nil {
		t.Fatal("the replacement took an unexpired lease")
	}
	f.exec("UPDATE tv_live_coordinator SET expires_at=clock_timestamp()")
	if err := other.coordinator.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Hub.Join(ctx, req); err != nil {
		t.Fatalf("fresh claim after expiry: %v", err)
	}
	// The lease names another server long before this one's own deadline.
	f.exec("UPDATE tv_live_coordinator SET owner_id='another', expires_at=clock_timestamp() + interval '30 seconds'")
	if err := other.coordinator.refresh(ctx); err == nil || other.coordinator.current() != nil || len(other.Hub.Ingests()) != 0 {
		t.Fatalf("a lease held by another server kept the feed open: %v", err)
	}
}
