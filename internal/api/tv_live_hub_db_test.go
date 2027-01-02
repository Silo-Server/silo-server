package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// liveSources is the source part's SourceStore as the hub reads it: the one
// live source of the test, allowing limit streams.
type liveSources struct {
	*livetvfake.SourceStore
	id    string
	limit int
}

func (s liveSources) GetPlaybackSource(_ context.Context, id string) (livetv.Source, error) {
	if id != s.id {
		return livetv.Source{}, livetv.ErrNotFound
	}
	return livetv.Source{Source: tv.Source{ID: id, Kind: tv.SourceKindPlaylist, Enabled: true}, StreamLimit: s.limit}, nil
}

type openGuard struct{}

func (g openGuard) Recheck(ctx context.Context, id string) (livetv.Session, error) {
	return g.Authorize(ctx, id)
}

func (openGuard) Authorize(context.Context, string) (livetv.Session, error) {
	return livetv.Session{}, livetv.ErrSessionEnded
}

// liveRoute is a server built by the server's own router, with one signed-in
// account allowed one stream, its profile, and one live channel of a
// playlist source of one stream.
type liveRoute struct {
	t            *testing.T
	pool         *pgxpool.Pool
	url, token   string
	profile      string
	userID       int
	channelID    string
	installation string
	settings     *serversettings.ServerSettingsRepo
	playback     *playback.SessionManager
	hub          *evt.Hub
	envelopes    <-chan evt.Envelope
	// feeder is the source, whose Info a test sets before it starts a session.
	feeder *livetvfake.Feeder
}

// Wait for the core to drain its feeds and release the shared lease
// before closing a test's database pool.
func serveLiveTestAPI(t *testing.T, deps Dependencies, advertise bool) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	if advertise {
		t.Setenv("SILO_PEER_URL", "http://"+server.Listener.Addr().String())
	} else {
		t.Setenv("SILO_PEER_URL", "")
	}
	var shutdown []<-chan struct{}
	app, stop := context.WithCancel(context.Background())
	deps.AppContext = app
	deps.RegisterShutdownWork = func(done <-chan struct{}) { shutdown = append(shutdown, done) }
	server.Config.Handler = NewRouter(deps)
	server.Start()
	t.Cleanup(func() {
		server.Close()
		stop()
		for _, done := range shutdown {
			<-done
		}
	})
	return server
}

func newLiveRoute(t *testing.T, enabled bool) *liveRoute {
	t.Helper()
	return newLiveRouteWith(t, enabled, false)
}

// newLiveRouteWith is newLiveRoute for a server that has an address for its
// peers when peers is set, and more parts than the fakes.
func newLiveRouteWith(t *testing.T, enabled, peers bool, more ...liveTVPart) *liveRoute {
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
	f := &liveRoute{t: t, pool: pool, settings: serversettings.NewServerSettingsRepo(pool), playback: playback.NewSessionManager(0, 0)}
	cfg := f.seedAccount()
	sourceID := f.seedChannel(enabled)
	f.useParts(sourceID)
	for _, part := range more {
		registerLiveTVPart(part)
	}
	events := evt.NewHub("live-route-test", nil)
	f.hub = events
	envelopes, unsubscribe := events.Subscribe()
	t.Cleanup(unsubscribe)
	f.envelopes = envelopes
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	server := serveLiveTestAPI(t, Dependencies{Config: cfg, DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "live-route-test", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), SessionMgr: f.playback, EventsHub: events}, peers)
	f.url = server.URL
	return f
}

func (f *liveRoute) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// seedAccount makes the account, its profile, its login session and its
// access token, and answers the server's config.
func (f *liveRoute) seedAccount() *config.Config {
	t, ctx := f.t, f.t.Context()
	prefix := fmt.Sprintf("live-route-%d-", time.Now().UnixNano())
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role, max_streams, live_access) VALUES ($1, 'user', 1, 'all') RETURNING id`, prefix+"user").Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, f.userID) })
	f.profile = prefix + "profile"
	f.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, f.profile, f.userID)
	loginID := uuid.NewString()
	if err := auth.NewSessionRepository(f.pool).Create(ctx, models.AuthSession{ID: loginID, UserID: f.userID, DeviceName: "test",
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.JWTSecret = "live-route-test-secret-0123456789abcdef"
	if f.token, err = auth.NewJWTService(cfg.Auth.JWTSecret, time.Hour, time.Hour).GenerateAccessToken(f.userID, models.RoleUser, loginID); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// seedChannel makes the live channel, optionally enables TV, and answers
// the channel's source.
func (f *liveRoute) seedChannel(enabled bool) string {
	t, ctx := f.t, f.t.Context()
	sourceID := f.profile + "-source"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, $2, $1)`, sourceID, tv.SourceKindPlaylist)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, sourceID) })
	channel, err := tv.NewRepository(f.pool).CreateChannel(ctx, tv.Channel{SourceID: sourceID, SourceChannelID: f.profile + "-c", Name: "Antenna", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	f.channelID = channel.ID
	if enabled {
		if err := f.settings.SetMany(ctx, map[string]string{tv.SettingEnabled: "true", tv.SettingLiveEnabled: "true"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = ANY ($1)`, []string{tv.SettingEnabled, tv.SettingLiveEnabled})
	})
	if f.installation, err = diagnostics.ServerInstanceID(ctx, f.settings); err != nil {
		t.Fatal(err)
	}
	return sourceID
}

// useParts builds the live core from this part, the admin stream list, the
// server's planner and the contract's fakes for the source, packaging and
// delivery parts.
func (f *liveRoute) useParts(sourceID string) {
	f.feeder = &livetvfake.Feeder{Info: livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac",
		AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}}
	var hubPart, streamsPart liveTVPart
	for _, part := range liveTVParts {
		switch part.Name {
		case "hub":
			hubPart = part
		case "streams":
			streamsPart = part
		}
	}
	setLiveParts(f.t, hubPart, streamsPart, liveTVPart{Name: "fakes", Build: func(_ Dependencies, core *liveTV) error {
		core.Sources = liveSources{SourceStore: livetvfake.NewSourceStore(), id: sourceID, limit: 1}
		core.Adapters = fakeAdapters{&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}}
		core.Feeder = f.feeder
		core.Planner, core.Packager = hls.NewPlanner(), &livetvfake.Packager{}
		core.Grants, core.FetchGuard, core.Delivery = livetvfake.Grants{}, openGuard{}, http.NotFoundHandler()
		return nil
	}})
}

// call sends a request as the profile and decodes the answer into out.
func (f *liveRoute) call(method, path, body string, out any) int {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.t.Context(), method, f.url+"/api/v2"+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("X-Profile-Id", f.profile)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, _ := io.ReadAll(response.Body)
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			f.t.Fatalf("%s %s answered %d %s", method, path, response.StatusCode, data)
		}
	}
	return response.StatusCode
}

func (f *liveRoute) start(player, attempt string, out any) int {
	body := fmt.Sprintf(`{"installation_id":%q,"player_instance_id":%q,"attempt_id":%q,"client_capabilities":{}}`, f.installation, player, attempt)
	return f.call(http.MethodPost, "/tv/channels/"+f.channelID+"/session", body, out)
}

// lists reports whether the profile's channel list has the live channel.
func (f *liveRoute) lists() bool {
	f.t.Helper()
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if status := f.call(http.MethodGet, "/tv/channels", "", &page); status != http.StatusOK {
		f.t.Fatalf("channel list: %d", status)
	}
	for _, item := range page.Items {
		if item.ID == f.channelID {
			return true
		}
	}
	return false
}

func (f *liveRoute) offered() bool {
	var capabilities apiv2.TVCapabilities
	f.call(http.MethodGet, "/tv/capabilities", "", &capabilities)
	return slices.Contains(capabilities.SupportedModes, "live")
}

// told reports whether the events published so far include the session's
// end for its profile with reason, and a capacity change for
// administrators.
func (f *liveRoute) told(sessionID, reason string, seen map[string]bool) bool {
	for {
		select {
		case envelope := <-f.envelopes:
			switch envelope.Event {
			case tv.EventSessionEnded:
				var body tv.SessionEnded
				_ = json.Unmarshal(envelope.Data, &body)
				seen[envelope.Event] = envelope.ProfileID == f.profile && body.SessionID == sessionID && body.Reason == reason
			case tv.EventCapacityChanged:
				seen[envelope.Event] = envelope.AdminOnly
			}
		default:
			return seen[tv.EventSessionEnded] && seen[tv.EventCapacityChanged]
		}
	}
}

// eventually polls cond, which reads observable state, until it holds.
func (f *liveRoute) eventually(what string, cond func() bool) {
	f.t.Helper()
	f.eventuallyWithin(10*time.Second, what, cond)
}

func (f *liveRoute) eventuallyWithin(patience time.Duration, what string, cond func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(patience)
	for !cond() {
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: not within %v", what, patience)
		}
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state: the settings refresh in the background.
	}
}

// admitted reports that access admits the profile to the channel now, as
// it was resolved for a request.
func (f *liveRoute) admitted() bool {
	_, err := liveTVOfProcess.Access.LiveAccess(f.t.Context(), access.Scope{UserID: f.userID, ProfileID: f.profile}, f.channelID, time.Now())
	return err == nil
}

// endsWhenAccessChanges starts a session, makes change, waits for access to
// refuse the scope the session started with, and then for a heartbeat to
// answer that the session ended because access changed.
func (f *liveRoute) endsWhenAccessChanges(attempt, change string, args ...any) {
	f.t.Helper()
	var session apiv2.TVLiveSession
	if status := f.start("tv", attempt, &session); status != http.StatusCreated {
		f.t.Fatalf("start %s: %d", attempt, status)
	}
	stored, err := liveTVOfProcess.SessionStore.Get(f.t.Context(), string(session.ID))
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(change, args...)
	// Access refuses the session's own scope, as a fetch would ask it, with
	// no heartbeat in between: it reads what the profile may watch now.
	f.eventually(change+" seen by access", func() bool {
		_, err := liveTVOfProcess.Access.LiveAccess(f.t.Context(), stored.Viewer.Scope, f.channelID, time.Now())
		return errors.Is(err, livetv.ErrNotFound)
	})
	f.eventually(change, func() bool {
		return f.call(http.MethodPost, "/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`, nil) == http.StatusGone
	})
	var ended apiv2.TVLiveSession
	if f.call(http.MethodGet, "/tv/sessions/"+string(session.ID), "", &ended); ended.EndReason != "access_changed" {
		f.t.Fatalf("after %s: %+v", change, ended)
	}
}

// TestLiveSessionRoutesThroughTheRouterDB drives the session routes through
// the server's own router, sign-in and profile included, with this part and
// the contract's fakes for the source, packaging and delivery parts: a start
// on a live channel answers a ready session with its master playlist, a
// repeat answers it again, the account's stream limit then refuses a second
// live session and a library playback alike, a heartbeat extends it, a
// source change ends it and tells its profile, a stop ends the next, a
// rating limit or a disabled channel ends a running session, and turning
// live channels off takes the channel out of the lineup.
func TestLiveSessionRoutesThroughTheRouterDB(t *testing.T) {
	f := newLiveRoute(t, true)
	f.eventually("live in supported_modes", f.offered)
	if !f.lists() {
		t.Fatal("the lineup leaves the live channel out while live channels are on")
	}
	var session, again apiv2.TVLiveSession
	if status := f.start("tv", "attempt-1", &session); status != http.StatusCreated || session.State != "ready" ||
		!strings.HasPrefix(session.MasterURL, livetv.DeliveryPrefix) || session.ChannelID != apiv2.ID(f.channelID) {
		t.Fatalf("start: %d %+v", status, session)
	}
	if status := f.start("tv", "attempt-1", &again); status != http.StatusCreated || again.ID != session.ID {
		t.Fatalf("a repeat: %d %+v", status, again)
	}
	var problem apiv2.Problem
	if status := f.start("phone", "attempt-2", &problem); status != http.StatusConflict || len(problem.Errors) != 1 || problem.Errors[0].Code != "account" {
		t.Fatalf("a second live stream past the account's limit: %d %+v", status, problem)
	}
	if _, err := f.playback.StartSessionWithContext(t.Context(), f.userID, f.profile, 1, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("a library playback beside the live session: %v, want the account's stream limit", err)
	}
	var beat apiv2.TVLiveSession
	if status := f.call(http.MethodPost, "/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`, &beat); status != http.StatusOK || beat.State != "ready" {
		t.Fatalf("heartbeat: %d %+v", status, beat)
	}

	// A source change ends the session and tells its profile.
	if err := liveTVOfProcess.Hub.EndChannel(t.Context(), f.channelID); err != nil {
		t.Fatal(err)
	}
	var ended apiv2.TVLiveSession
	if status := f.call(http.MethodGet, "/tv/sessions/"+string(session.ID), "", &ended); status != http.StatusOK || ended.EndReason != "source_changed" || ended.MasterURL != "" {
		t.Fatalf("after the source changed: %d %+v", status, ended)
	}
	seen := map[string]bool{}
	f.eventually("tv.session_ended and tv.capacity_changed", func() bool { return f.told(string(session.ID), "source_changed", seen) })
	if status := f.call(http.MethodPost, "/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`, &problem); status != http.StatusGone {
		t.Fatalf("a heartbeat of the ended session: %d", status)
	}

	// The next session, stopped by its player.
	var next apiv2.TVLiveSession
	if status := f.start("tv", "attempt-3", &next); status != http.StatusCreated {
		t.Fatalf("a new attempt: %d %+v", status, next)
	}
	if status := f.call(http.MethodDelete, "/tv/sessions/"+string(next.ID), "", nil); status != http.StatusNoContent {
		t.Fatalf("stop: %d", status)
	}
	if f.call(http.MethodGet, "/tv/sessions/"+string(next.ID), "", &ended); ended.EndReason != "stopped" {
		t.Fatalf("after stop: %+v", ended)
	}

	// The playback policy that refuses the account's library titles refuses
	// its channels.
	f.playback.SetAdmissionDecider(func(context.Context, playback.AdmissionRequest) (playback.AdmissionDecision, error) {
		return playback.AdmissionDecision{ReasonCode: policy.ReasonCodeCustomDenial}, nil
	})
	if status := f.start("tv", "attempt-policy", &problem); status != http.StatusForbidden || problem.Type != apiv2.TypePermissionDenied.URI() {
		t.Fatalf("a start the policy denies: %d %+v", status, problem)
	}
	f.playback.SetAdmissionDecider(nil)

	// What the profile may watch changes under a running session: a rating
	// limit it now has ends it at its next heartbeat, and a channel that is
	// disabled ends it within the access check's reuse of an answer.
	f.endsWhenAccessChanges("attempt-5", `UPDATE user_profiles SET max_content_rating = 'G' WHERE id = $1`, f.profile)
	f.exec(`UPDATE user_profiles SET max_content_rating = '' WHERE id = $1`, f.profile)
	f.eventually("the limit lifted", f.admitted)
	f.endsWhenAccessChanges("attempt-6", `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.channelID)
	f.exec(`UPDATE tv_channels SET enabled = true WHERE id = $1`, f.channelID)
	f.eventually("the channel enabled", f.admitted)

	// Turning live channels off takes the channel out of the lineup and
	// refuses a start as if it did not exist.
	if err := f.settings.Set(t.Context(), tv.SettingLiveEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	f.eventually("the lineup without the live channel", func() bool { return !f.lists() })
	if status := f.start("tv", "attempt-4", &problem); status != http.StatusNotFound {
		t.Fatalf("a start while live channels are off: %d %+v", status, problem)
	}
}

// TestLiveConversionSettingsThroughTheRouterDB: the administrator's settings
// for 4K and for tone mapping hold for a live channel that needs either, and a
// change holds from the next start on.
func TestLiveConversionSettingsThroughTheRouterDB(t *testing.T) {
	for name, tc := range map[string]struct {
		key  string
		info livetv.StreamInfo
	}{
		"4K": {config.Allow4KTranscodeSettingKey,
			livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, Width: 3840, Height: 2160, FrameRate: 50}},
		"tone mapping": {config.PlaybackTranscodeSoftwareToneMapSettingKey,
			livetv.StreamInfo{VideoCodec: "hevc", BitDepth: 10, Chroma: livetv.Chroma420, Width: 1920, Height: 1080, FrameRate: 50, DynamicRange: livetv.DynamicRangeHDR10}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLiveRoute(t, true)
			f.feeder.Info = tc.info
			f.eventually("live in supported_modes", f.offered)
			t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, tc.key) })
			set := func(value string) {
				t.Helper()
				if err := f.settings.Set(t.Context(), tc.key, value); err != nil {
					t.Fatal(err)
				}
			}
			var problem apiv2.Problem
			set("false")
			if status := f.start("tv", "off", &problem); status != http.StatusConflict || len(problem.Errors) != 1 || problem.Errors[0].Code != "conversion_off" {
				t.Fatalf("a start while it is off: %d %+v; want 409 conversion_off", status, problem)
			}
			set("true")
			var session apiv2.TVLiveSession
			if status := f.start("tv", "on", &session); status != http.StatusCreated {
				t.Fatalf("a start once it is on: %d %+v; want 201", status, session)
			}
		})
	}
}

// TestAnExpiredSessionSaysWhyThroughTheRouterDB: a session whose player sent
// nothing for the expiry reads, through the router, as ended with
// end_reason expired, and its heartbeat answers 410 tv_session_ended, for a
// further expiry after it ended; after that it is not found. The store's
// record is moved to the expiry, as a player that went quiet leaves it.
func TestAnExpiredSessionSaysWhyThroughTheRouterDB(t *testing.T) {
	f := newLiveRoute(t, true)
	f.eventually("live in supported_modes", f.offered)
	expire := func(attempt string, at time.Time) string {
		t.Helper()
		var session apiv2.TVLiveSession
		if status := f.start("tv", attempt, &session); status != http.StatusCreated {
			t.Fatalf("start %s: %d", attempt, status)
		}
		if _, err := liveTVOfProcess.SessionStore.Touch(t.Context(), string(session.ID), at, nil); err != nil {
			t.Fatal(err)
		}
		return "/tv/sessions/" + string(session.ID)
	}

	path := expire("expires-1", time.Now())
	var read apiv2.TVLiveSession
	if status := f.call(http.MethodGet, path, "", &read); status != http.StatusOK || read.State != "ended" || read.EndReason != "expired" || read.MasterURL != "" {
		t.Fatalf("an expired session reads %d %+v; want ended, expired", status, read)
	}
	var problem apiv2.Problem
	if status := f.call(http.MethodPost, path+"/heartbeat", `{"is_paused":false}`, &problem); status != http.StatusGone || !strings.HasSuffix(problem.Type, "/tv_session_ended") {
		t.Fatalf("a heartbeat of an expired session: %d %+v", status, problem)
	}

	// Ended so long ago that its record is no longer kept.
	path = expire("expires-2", time.Now().Add(-livetv.SessionExpiry-time.Second))
	if status := f.call(http.MethodGet, path, "", &problem); status != http.StatusNotFound || !strings.HasSuffix(problem.Type, "/not_found") {
		t.Fatalf("a session past its keeping: %d %+v", status, problem)
	}
}

// A live limit belongs to the account, even when a second player joins
// the same channel. An unlimited override still leaves the overall limit in force.
func TestLiveStreamLimitInheritanceDB(t *testing.T) {
	f := newLiveRoute(t, true)
	ctx := t.Context()
	groups := access.NewGroupStore(f.pool)
	group, err := groups.Create(ctx, access.CreateGroupInput{Name: f.profile, MaxStreams: 3, ConditionalLiveStreams: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), "DELETE FROM access_groups WHERE id=$1", group.ID) })
	changed, err := groups.Update(ctx, group.ID, access.UpdateGroupInput{ConditionalLiveStreams: new(1)})
	if err != nil || changed.Revision == group.Revision || changed.ConditionalLiveStreams != 1 {
		t.Fatalf("live limit update: %+v, %v", changed, err)
	}
	f.exec("UPDATE users SET max_streams=NULL, access_group_id=$1 WHERE id=$2", group.ID, f.userID)
	f.eventually("live in supported_modes", f.offered)
	var first, second apiv2.TVLiveSession
	if status := f.start("tv", "first", &first); status != http.StatusCreated {
		t.Fatalf("first live stream: %d", status)
	}
	var problem apiv2.Problem
	if status := f.start("phone", "capped", &problem); status != http.StatusConflict || len(problem.Errors) != 1 || problem.Errors[0].Code != "account" {
		t.Fatalf("inherited limit: %d %+v", status, problem)
	}
	repo := auth.NewUserRepository(f.pool)
	if err := repo.Update(ctx, f.userID, models.UpdateUserInput{ConditionalLiveStreams: models.SetValue(models.UnlimitedLiveStreams)}); err != nil {
		t.Fatal(err)
	}
	if status := f.start("phone", "override", &second); status != http.StatusCreated {
		t.Fatalf("unlimited override: %d", status)
	}
	if _, err := f.playback.StartSessionWithContext(ctx, f.userID, f.profile, 1, playback.PlayDirect, false); err != nil {
		t.Fatal(err)
	}
	if status := f.start("other", "total", &problem); status != http.StatusConflict {
		t.Fatalf("total stream limit: %d", status)
	}
}
