package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// deliveryRoute is liveRoute with this part in place of the delivery fakes:
// the server's own router, the hub and sessions part, this part, and the
// contract's fakes for the source part and a packager of the test's.
type deliveryRoute struct {
	*liveRoute
	activity  *recordedActivityLog
	telemetry *streamtelemetry.Registry
	client    *http.Client
	// grants are the grants of every session started, for the logs to be
	// searched for.
	grants []string
}

// recordedActivityLog keeps what the activity log was given.
type recordedActivityLog struct {
	mu      sync.Mutex
	entries []activitylog.LogEntry
}

func (r *recordedActivityLog) Write(entry activitylog.LogEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
}
func (r *recordedActivityLog) Close() error { return nil }

func (r *recordedActivityLog) all() []activitylog.LogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]activitylog.LogEntry(nil), r.entries...)
}

func newDeliveryRoute(t *testing.T, packager livetv.Packager) *deliveryRoute {
	t.Helper()
	// A database of its own: the test turns TV and live channels on, and
	// switches the Live TV access mode, which are server-wide rows.
	dsn := dbtest.Own(t)
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &liveRoute{t: t, pool: pool, settings: serversettings.NewServerSettingsRepo(pool), playback: playback.NewSessionManager(0, 0)}
	cfg := f.seedAccount()
	// Several sessions at once: the account's stream limit is not what
	// this test is about.
	f.exec(`UPDATE users SET max_streams = 0 WHERE id = $1`, f.userID)
	sourceID := f.seedChannel(true)
	var hubPart, deliveryPart liveTVPart
	for _, part := range liveTVParts {
		switch part.Name {
		case "hub":
			hubPart = part
		case "delivery":
			deliveryPart = part
		}
	}
	if deliveryPart.Build == nil {
		t.Fatal("the delivery part is not registered")
	}
	setLiveParts(t, hubPart, deliveryPart, liveTVPart{Name: "fakes", Build: func(_ Dependencies, core *liveTV) error {
		core.Sources = liveSources{SourceStore: livetvfake.NewSourceStore(), id: sourceID, limit: 4}
		core.Adapters = fakeAdapters{&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}}
		core.Feeder = &livetvfake.Feeder{Info: livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac",
			AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}}
		core.Planner, core.Packager = livetvfake.Planner{}, packager
		return nil
	}})
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	route := f.serveDelivery(Dependencies{Config: cfg, DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "live-delivery-test", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), SessionMgr: f.playback}, false)
	f.eventually("live in supported_modes", f.offered)
	return route
}

func (f *liveRoute) serveDelivery(deps Dependencies, advertise bool) *deliveryRoute {
	f.t.Helper()
	activity := &recordedActivityLog{}
	cfg := streamtelemetry.DefaultConfig(deps.NodeID)
	cfg.Enabled = true
	deps.StreamTelemetry = streamtelemetry.NewRegistry(cfg, nil, nil)
	deps.ActivityLogWriter = activity
	server := serveLiveTestAPI(f.t, deps, advertise)
	f.url = server.URL
	return &deliveryRoute{liveRoute: f, activity: activity, telemetry: deps.StreamTelemetry, client: server.Client()}
}

// The dashboard counts viewer-facing routes from each server's snapshot.
// A transfer would put live playback in the download total.
func (f *deliveryRoute) checkPlaybackEgress(id apiv2.ID, want int64) {
	f.t.Helper()
	snapshot := f.telemetry.Sweep()
	var playbackBytes int64
	for _, session := range snapshot.Sessions {
		for _, route := range session.Routes {
			if route.Role != streamtelemetry.RoleViewerEgress || route.BytesAccepted == 0 {
				continue
			}
			if session.SessionID != string(id) || route.Class != streamtelemetry.ClassPlayback || route.Method != http.MethodGet {
				f.t.Errorf("%s: %d viewer bytes outside the live session's playback GET", snapshot.NodeID, route.BytesAccepted)
			}
			playbackBytes += route.BytesAccepted
		}
	}
	if playbackBytes != want || len(snapshot.Transfers) != 0 {
		f.t.Errorf("%s: %d viewer playback bytes and %d downloads, want %d bytes and no downloads", snapshot.NodeID, playbackBytes, len(snapshot.Transfers), want)
	}
}

// fetched is one answer of a delivery path.
type fetched struct {
	status int
	header http.Header
	body   string
}

// get fetches a delivery path as a player does: no credential, no profile.
func (f *deliveryRoute) get(method, path string, header ...string) fetched {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.t.Context(), method, f.url+path, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	response, err := f.client.Do(request)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return fetched{status: response.StatusCode, header: response.Header, body: string(body)}
}

// raw sends a request line exactly as written, which an HTTP client would
// clean or escape.
func (f *deliveryRoute) raw(method, target string) int {
	f.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: silo.example.test\r\nConnection: close\r\n\r\n", method, target); err != nil {
		f.t.Fatal(err)
	}
	var status int
	if _, err := fmt.Fscanf(conn, "HTTP/1.1 %d", &status); err != nil {
		return 0
	}
	return status
}

// startSession starts a session as the profile and answers it.
func (f *deliveryRoute) startSession(player string) apiv2.TVLiveSession {
	f.t.Helper()
	var session apiv2.TVLiveSession
	if status := f.start(player, uuid.NewString(), &session); status != http.StatusCreated || session.State != "ready" {
		f.t.Fatalf("start for %s: %d %+v", player, status, session)
	}
	f.grants = append(f.grants, grantOf(session.MasterURL))
	return session
}

// segmentOf is the newest segment the session's media playlist lists.
func (f *deliveryRoute) segmentOf(master string) string {
	f.t.Helper()
	media := f.get(http.MethodGet, strings.TrimSuffix(master, livetv.MasterName)+"e/1/"+livetv.MediaName)
	if media.status != http.StatusOK {
		f.t.Fatalf("media playlist: %d", media.status)
	}
	var last string
	for line := range strings.Lines(media.body) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			last = line
		}
	}
	return strings.TrimSuffix(master, livetv.MasterName) + "e/1/" + last
}

// endsAfter fetches a segment of the session, makes change, waits for the
// session's next fetch to be refused as ended, and reads why it ended.
func (f *deliveryRoute) endsAfter(session apiv2.TVLiveSession, what string, change func()) livetv.EndReason {
	f.t.Helper()
	segment := f.segmentOf(session.MasterURL)
	if got := f.get(http.MethodGet, segment); got.status != http.StatusOK {
		f.t.Fatalf("%s: a fetch before it: %d", what, got.status)
	}
	change()
	f.eventually(what, func() bool { return f.get(http.MethodGet, segment).status == http.StatusGone })
	ended, err := liveTVOfProcess.SessionStore.Get(f.t.Context(), string(session.ID))
	if err != nil {
		f.t.Fatalf("%s: %v", what, err)
	}
	return ended.EndReason
}

// signIn makes a new login session for the account and uses its token.
func (f *deliveryRoute) signIn() string {
	f.t.Helper()
	loginID := uuid.NewString()
	if err := auth.NewSessionRepository(f.pool).Create(f.t.Context(), models.AuthSession{ID: loginID, UserID: f.userID, DeviceName: "test",
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
	token, err := auth.NewJWTService("live-route-test-secret-0123456789abcdef", time.Hour, time.Hour).GenerateAccessToken(f.userID, models.RoleUser, loginID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.token = token
	return loginID
}

func grantOf(master string) string {
	return strings.TrimSuffix(strings.TrimPrefix(master, livetv.DeliveryPrefix), "/"+livetv.MasterName)
}

// panicking is the fake packager's rendition with one segment whose open
// panics, to reach the server's panic log through this part.
type panicking struct{ livetvfake.Packager }

type panickingRendition struct{ livetv.Rendition }

func (p *panicking) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	r, err := p.Packager.Start(ctx, req)
	return panickingRendition{r}, err
}

func (r panickingRendition) OpenSegment(ctx context.Context, epoch int64, name string) (livetv.Segment, error) {
	if name == "seg_000007.ts" {
		panic("a rendition failed")
	}
	return r.Rendition.OpenSegment(ctx, epoch, name)
}

// TestLiveDeliveryThroughTheRouterDB plays sessions of the merged hub and
// sessions part through the server's own router and this part: a player
// with no credential fetches the master playlist, the media playlist and a
// segment (ranges, CORS), and each way a session ends refuses its next fetch
// with 410: a stop (its grant replayed), expiry, a revoked collection grant,
// restricted access, a sign-out, and a login session revoked behind the
// server's back. Unknown, cut, altered and
// spliced grants, path tricks and other methods are refused. Nothing the
// request log, the panic log or the activity log wrote holds a grant.
func TestLiveDeliveryThroughTheRouterDB(t *testing.T) {
	var logs bytes.Buffer
	var logMu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&logs, &logMu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newDeliveryRoute(t, &panicking{})
	first, segment := f.plays()
	second := f.startSession("phone")
	f.refusesStrangers(first, second, segment)
	f.endsOnStopAndExpiry(first, second, segment)
	f.checkPlaybackEgress(first.ID, 6) // "data" and "ta"
	f.endsWhenAccessChanges()
	f.endsWhenRestricted()
	f.endsWhenSignedOut()

	logMu.Lock()
	written := logs.String()
	logMu.Unlock()
	f.loggedNoGrant(written)
}

// plays starts a session and fetches what a player does; it answers the
// session and its newest segment.
func (f *deliveryRoute) plays() (apiv2.TVLiveSession, string) {
	t := f.t
	first := f.startSession("tv")
	master := f.get(http.MethodGet, first.MasterURL)
	if master.status != http.StatusOK || master.header.Get("Content-Type") != livetv.ContentTypeHLS ||
		!strings.Contains(master.header.Get("Cache-Control"), "no-store") || master.header.Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(master.body, "e/1/"+livetv.MediaName) {
		t.Fatalf("master: %+v", master)
	}
	segment := f.segmentOf(first.MasterURL)
	got := f.get(http.MethodGet, segment)
	if got.status != http.StatusOK || got.header.Get("Content-Type") != livetv.ContentTypeTS || got.body != "data" ||
		got.header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(got.header.Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Fatalf("segment: %+v", got)
	}
	f.checkSegmentRange(segment)
	for _, path := range []string{first.MasterURL, strings.TrimSuffix(first.MasterURL, livetv.MasterName) + "e/1/" + livetv.MediaName} {
		if got = f.get(http.MethodHead, path); got.status != http.StatusOK || got.body != "" || got.header.Get("Content-Length") == "" {
			t.Fatalf("HEAD: %+v", got)
		}
	}
	// One rendition read panics, for the server's panic log.
	if got = f.get(http.MethodGet, strings.TrimSuffix(first.MasterURL, livetv.MasterName)+"e/1/seg_000007.ts"); got.status != http.StatusInternalServerError {
		t.Errorf("a rendition that panicked: %d", got.status)
	}
	return first, segment
}

// Only the two bytes in the successful range contribute to playback.
func (f *deliveryRoute) checkSegmentRange(segment string) {
	f.t.Helper()
	if got := f.get(http.MethodGet, segment, "Range", "bytes=2-"); got.status != http.StatusPartialContent || got.body != "ta" {
		f.t.Fatalf("a range of the segment: %+v", got)
	}
	if got := f.get(http.MethodHead, segment); got.status != http.StatusOK || got.body != "" || got.header.Get("Content-Length") != "4" {
		f.t.Fatalf("segment HEAD: %+v", got)
	}
	if got := f.get(http.MethodGet, segment, "Range", "bytes=4-"); got.status != http.StatusRequestedRangeNotSatisfiable || got.body == "" {
		f.t.Fatalf("range past the segment: %d, %d body bytes", got.status, len(got.body))
	}
}

// refusesStrangers sends grants that are not this server's, path tricks
// and other methods.
func (f *deliveryRoute) refusesStrangers(first, second apiv2.TVLiveSession, segment string) {
	t := f.t
	grant := grantOf(first.MasterURL)
	raw, _ := base64.RawURLEncoding.DecodeString(grant)
	otherRaw, _ := base64.RawURLEncoding.DecodeString(grantOf(second.MasterURL))
	spliced := base64.RawURLEncoding.EncodeToString(append(append([]byte{}, raw[:len(raw)-32]...), otherRaw[len(otherRaw)-32:]...))
	for name, g := range map[string]string{"wrong": strings.Repeat("Q", len(grant)), "truncated": grant[:len(grant)-2],
		"altered": grant[:5] + "_" + grant[6:], "cross-session": spliced} {
		if got := f.get(http.MethodGet, livetv.DeliveryPrefix+g+"/"+livetv.MasterName); got.status != http.StatusNotFound ||
			!strings.Contains(got.header.Get("Cache-Control"), "no-store") {
			t.Errorf("a %s grant: %d %v", name, got.status, got.header)
		}
	}
	base := livetv.DeliveryPrefix + grant + "/"
	for _, target := range []string{
		base + "e/1/../../" + livetv.MasterName,
		base + "e/1/..%2F..%2F" + livetv.MasterName,
		base + "e%2F1%2F" + livetv.MediaName,
		base + "e/1/%2e%2e/index.m3u8",
		base + "e/1/seg_000008.ts%00",
		base + "e/01/" + livetv.MediaName,
		livetv.DeliveryPrefix + "../" + grant + "/" + livetv.MasterName,
		base + "../../x",
		livetv.DeliveryPrefix + "x/" + grant + "/" + livetv.MasterName,
		base + "e/1/" + strings.Repeat("a", 8000),
		livetv.DeliveryPrefix + strings.Repeat("A", 8000) + "/" + livetv.MasterName,
	} {
		if status := f.raw(http.MethodGet, target); status == http.StatusOK || status == http.StatusPartialContent {
			t.Errorf("%.120q answered %d", target, status)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, "PROPFIND", "BREW"} {
		if status := f.raw(method, segment); status == http.StatusOK || status == 0 {
			t.Errorf("%s of a segment: %d", method, status)
		}
	}
}

// endsOnStopAndExpiry stops the first session and replays its grant, then
// lets the second one's record outlive its time.
func (f *deliveryRoute) endsOnStopAndExpiry(first, second apiv2.TVLiveSession, segment string) {
	t := f.t
	if status := f.call(http.MethodDelete, "/tv/sessions/"+string(first.ID), "", nil); status != http.StatusNoContent {
		t.Fatalf("stop: %d", status)
	}
	for _, path := range []string{first.MasterURL, segment} {
		if got := f.get(http.MethodGet, path); got.status != http.StatusGone || !strings.Contains(got.header.Get("Cache-Control"), "no-store") {
			t.Errorf("replayed after stop: %d %v", got.status, got.header)
		}
	}
	if got := f.get(http.MethodGet, second.MasterURL); got.status != http.StatusOK {
		t.Fatalf("the other session after the stop: %d", got.status)
	}
	if _, err := liveTVOfProcess.SessionStore.Touch(t.Context(), string(second.ID), time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(http.MethodGet, second.MasterURL); got.status != http.StatusGone {
		t.Errorf("an expired session: %d", got.status)
	}
}

// endsWhenAccessChanges: a child profile that loses the collection grant it
// watched through has its running session ended at its next fetch, with no
// heartbeat. TestLiveSessionRoutesThroughTheRouterDB ends sessions by a disabled
// channel and by a tightened rating limit.
func (f *deliveryRoute) endsWhenAccessChanges() {
	t := f.t
	collection := "live-delivery-" + uuid.NewString()
	f.exec(`INSERT INTO tv_collections (id, name) VALUES ($1, 'Granted')`, collection)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection)
	})
	f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, collection, f.channelID)
	f.exec(`INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, f.userID, f.profile, collection)
	f.exec(`UPDATE user_profiles SET is_child = true WHERE id = $1`, f.profile)
	f.eventually("the child admitted through the grant", f.admitted)
	session := f.startSession("tv")
	if reason := f.endsAfter(session, "the grant revoked", func() {
		f.exec(`DELETE FROM tv_access_allowances WHERE profile_id = $1`, f.profile)
	}); reason != livetv.EndAccessChanged {
		t.Errorf("a revoked grant ended the session as %q", reason)
	}
	f.exec(`UPDATE user_profiles SET is_child = false WHERE id = $1`, f.profile)
	f.eventually("the grant no longer needed", f.admitted)
}

// endsWhenRestricted: a session watched by a profile that is not an
// administrator's ends at its next fetch, with no heartbeat and no cue, when
// the access mode turns restricted with nothing allowing the channel. Losing an
// allowance of the group or of the account is
// TestALostAllowanceEndsLiveAccessDB's.
func (f *deliveryRoute) endsWhenRestricted() {
	mode := func(m string) {
		f.exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', $1) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, m)
	}
	session := f.startSession("tv")
	if reason := f.endsAfter(session, "the mode turned restricted", func() { mode("restricted") }); reason != livetv.EndAccessChanged {
		f.t.Errorf("restricted mode ended the session as %q", reason)
	}
	mode("everyone")
	f.eventually("everyone again", f.admitted)
}

// endsWhenSignedOut: a login session revoked where no hook sees it (another
// server, or the database by hand) ends its live session through the fetch
// guard's check; a sign-out ends it at once through the sign-out hook.
func (f *deliveryRoute) endsWhenSignedOut() {
	t := f.t
	f.signIn()
	behind := f.startSession("tv")
	if reason := f.endsAfter(behind, "the login session revoked", func() {
		f.exec(`UPDATE auth_sessions SET revoked_at = now() WHERE id = $1`, liveSessionLogin(t, behind))
	}); reason != livetv.EndSignedOut {
		t.Errorf("a revoked login session ended the session as %q", reason)
	}
	f.signIn()
	out := f.startSession("tv")
	if status := f.call(http.MethodPost, "/auth/logout", "", nil); status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("logout: %d", status)
	}
	if got := f.get(http.MethodGet, out.MasterURL); got.status != http.StatusGone {
		t.Errorf("the first fetch after sign-out: %d", got.status)
	}
	if ended, _ := liveTVOfProcess.SessionStore.Get(t.Context(), string(out.ID)); ended.EndReason != livetv.EndSignedOut {
		t.Errorf("sign-out ended the session as %q", ended.EndReason)
	}
}

// loggedNoGrant reads what the server logged through slog (the request log,
// the panic log, this part's own lines) and the activity log, for every
// grant this test was given.
func (f *deliveryRoute) loggedNoGrant(written string) {
	t := f.t
	if !strings.Contains(written, livetv.DeliveryPrefix) {
		t.Fatalf("the request log has no delivery request at all:\n%.2000s", written)
	}
	if !strings.Contains(written, "a rendition failed") {
		t.Errorf("the rendition's panic was not logged")
	}
	entries := f.activity.all()
	if len(entries) == 0 {
		t.Fatal("the activity log recorded nothing")
	}
	for _, g := range f.grants {
		if strings.Contains(written, g) {
			t.Errorf("the server's log holds a grant")
		}
		for _, entry := range entries {
			if strings.Contains(entry.Path, g) || strings.Contains(entry.PathPattern, g) {
				t.Errorf("the activity log holds a grant: %q", entry.PathPattern)
			}
		}
	}
}

// handOff makes a remote-playback handoff session bound to the profile, and
// uses its token.
func (f *deliveryRoute) handOff(profile string) {
	f.t.Helper()
	loginID, ends := uuid.NewString(), time.Now().Add(time.Hour)
	if err := auth.NewSessionRepository(f.pool).Create(f.t.Context(), models.AuthSession{ID: loginID, UserID: f.userID, DeviceName: "friend's TV",
		CreatedAt: time.Now(), ExpiresAt: ends, AbsoluteExpiresAt: &ends, Purpose: models.SessionPurposeRemotePlayback, BoundProfileID: profile}); err != nil {
		f.t.Fatal(err)
	}
	token, err := auth.NewJWTService("live-route-test-secret-0123456789abcdef", time.Hour, time.Hour).GenerateAccessToken(f.userID, models.RoleUser, loginID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.token = token
}

// TestAHandoffWatchesItsProfilesChannelsThroughTheRouterDB: a TV playing for
// a child profile on a remote-playback handoff sees and plays the channel the
// child is allowed, and no other channel, profile or session, and its live
// session ends when the TV signs out. It takes over a second: it has a
// database of its own, for the server-wide TV settings.
func TestAHandoffWatchesItsProfilesChannelsThroughTheRouterDB(t *testing.T) {
	f := newDeliveryRoute(t, &panicking{})
	parent, signedIn, allowed := f.profile, f.token, f.channelID
	hidden, err := tv.NewRepository(f.pool).CreateChannel(t.Context(), tv.Channel{SourceID: parent + "-source", SourceChannelID: parent + "-hidden", Name: "Late", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	child, collection := parent+"-child", "handoff-"+uuid.NewString()
	f.exec(`INSERT INTO user_profiles (id, user_id, name, is_child) VALUES ($1, $2, 'Child', true)`, child, f.userID)
	f.exec(`INSERT INTO tv_collections (id, name) VALUES ($1, 'For children')`, collection)
	f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, collection, allowed)
	f.exec(`INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, f.userID, child, collection)

	// The parent's own sign-in watches the channel the child may not see.
	f.channelID = hidden.ID
	f.eventually("the parent sees the hidden channel", f.lists)
	parents := f.startSession("parent's TV")

	// The child has an On Now row on Home. Its own sign-in is told so; the
	// handoff, which may not read the rows, is not.
	f.exec(`INSERT INTO tv_home_rows (id, source, collection_id) VALUES ($1, 'collection', $1)`, collection)
	homeRows := func() bool {
		var capabilities apiv2.TVCapabilities
		if status := f.call(http.MethodGet, "/tv/capabilities", "", &capabilities); status != http.StatusOK {
			t.Fatalf("capabilities: %d", status)
		}
		return capabilities.HomeRows
	}
	f.profile = child
	f.eventually("the child's own sign-in is told of the row", homeRows)
	f.handOff(child)
	if homeRows() {
		t.Error("the handoff is told of Home rows it may not read")
	}
	f.eventually("the child's channel in its lineup", func() bool { f.channelID = allowed; return f.lists() })
	f.channelID = hidden.ID
	if f.lists() {
		t.Error("the handoff lists a channel the child may not see")
	}
	channel, session := "/tv/channels/"+hidden.ID, "/tv/sessions/"+string(parents.ID)
	for _, request := range [][3]string{
		{http.MethodGet, channel, ""}, {http.MethodPost, channel + "/tune", ""},
		{http.MethodGet, session, ""}, {http.MethodPost, session + "/heartbeat", `{"is_paused":false}`},
	} {
		if status := f.call(request[0], request[1], request[2], nil); status != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", request[0], request[1], status)
		}
	}
	if status := f.start("friend's TV", uuid.NewString(), nil); status != http.StatusNotFound {
		t.Errorf("a start on the hidden channel: %d, want 404", status)
	}
	// Stopping what is not the profile's answers as if it were gone, and
	// stops nothing.
	if status := f.call(http.MethodDelete, session, "", nil); status != http.StatusNoContent {
		t.Errorf("a stop of the parent's session: %d", status)
	}
	if got := f.get(http.MethodGet, parents.MasterURL); got.status != http.StatusOK {
		t.Errorf("the parent's session after the handoff's stop: %d", got.status)
	}
	f.profile = parent
	if status := f.start("friend's TV", uuid.NewString(), nil); status != http.StatusForbidden {
		t.Errorf("a start as the parent: %d, want 403", status)
	}

	f.profile, f.channelID = child, allowed
	out := f.startSession("friend's TV")
	if got := f.get(http.MethodGet, f.segmentOf(out.MasterURL)); got.status != http.StatusOK {
		t.Fatalf("a segment: %d", got.status)
	}
	if status := f.call(http.MethodPost, "/auth/logout", "", nil); status != http.StatusNoContent && status != http.StatusOK {
		t.Fatalf("logout: %d", status)
	}
	if got := f.get(http.MethodGet, out.MasterURL); got.status != http.StatusGone {
		t.Errorf("the first fetch after the handoff signed out: %d, want 410", got.status)
	}

	// The sign-in that approved it goes on.
	f.token, f.profile = signedIn, parent
	var still apiv2.TVLiveSession
	if status := f.call(http.MethodGet, session, "", &still); status != http.StatusOK || still.State != "ready" {
		t.Errorf("the parent's session: %d %+v", status, still)
	}
}

// TestNoLogSinkHoldsAGrantClimbingOutOfThePrefix: a path whose dot segments
// climb out of the delivery prefix, or whose grant a segment in front of it
// moved along, carries the grant where no route takes it; every log sink
// writes such a path through the scrub.
func TestNoLogSinkHoldsAGrantClimbingOutOfThePrefix(t *testing.T) {
	const grant = "gr4nt-0f-a-l1ve-sess10n"
	for _, path := range []string{
		livetv.DeliveryPrefix + "../" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "/../../x",
		livetv.DeliveryPrefix + grant + "/..",
		livetv.DeliveryPrefix + "x/" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + "x/" + grant + "/e/1/" + livetv.MediaName,
	} {
		if got := auditmutation.RedactSecretPath(nil, path); strings.Contains(got, grant) {
			t.Errorf("%q is logged as %q", path, got)
		}
	}
}

// liveSessionLogin is the login session a live session was started under.
func liveSessionLogin(t *testing.T, session apiv2.TVLiveSession) string {
	t.Helper()
	held, err := liveTVOfProcess.SessionStore.Get(t.Context(), string(session.ID))
	if err != nil || held.Viewer.LoginSessionID == "" {
		t.Fatalf("the session's login session: %v %+v", err, held.Viewer)
	}
	return held.Viewer.LoginSessionID
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// directory is a packager whose every rendition serves one directory an
// FFmpeg run wrote: its playlist as epoch 1, its segments by the names in it.
type directory struct{ dir string }

type directoryRendition struct {
	root  *os.Root
	ready chan struct{}
	done  chan struct{}
}

func (d directory) Start(context.Context, livetv.PackageRequest) (livetv.Rendition, error) {
	root, err := os.OpenRoot(d.dir)
	if err != nil {
		return nil, err
	}
	r := &directoryRendition{root: root, ready: make(chan struct{}), done: make(chan struct{})}
	close(r.ready)
	return r, nil
}

func (r *directoryRendition) ID() string          { return "ffmpeg" }
func (r *directoryRendition) RepeatingClip() bool { return false }
func (r *directoryRendition) Plan() livetv.RenditionPlan {
	return livetv.RenditionPlan{VideoCopy: true}
}
func (r *directoryRendition) Inventory() livetv.Inventory { return livetv.Inventory{} }
func (r *directoryRendition) Epoch() int64                { return 1 }
func (r *directoryRendition) Ready() <-chan struct{}      { return r.ready }
func (r *directoryRendition) Done() <-chan struct{}       { return r.done }
func (r *directoryRendition) Err() error                  { return nil }
func (r *directoryRendition) Stop(context.Context) error  { return nil }
func (r *directoryRendition) playlist() ([]byte, error)   { return r.root.ReadFile("index.m3u8") }
func (r *directoryRendition) Master() []byte {
	return []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS=\"avc1.64001e,mp4a.40.2\"\n" + livetv.MediaPath(1) + "\n")
}

func (r *directoryRendition) Playlist(_ context.Context, epoch int64, _ time.Duration) (livetv.Playlist, error) {
	if epoch != 1 {
		return livetv.Playlist{}, livetv.ErrNotFound
	}
	body, err := r.playlist()
	return livetv.Playlist{Body: body}, err
}

func (r *directoryRendition) OpenSegment(_ context.Context, epoch int64, name string) (livetv.Segment, error) {
	if epoch != 1 || filepath.Ext(name) != ".ts" {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	file, err := r.root.Open(name)
	if err != nil {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return livetv.Segment{}, livetv.ErrNotFound
	}
	return livetv.Segment{ReadSeekCloser: file, Size: info.Size(), ContentType: livetv.ContentTypeTS}, nil
}

// TestFFmpegPlaysALiveSessionThroughTheRouterDB serves a stream FFmpeg made
// (H.264 and AAC in transport stream segments) through the delivery routes,
// and has ffprobe and ffmpeg read it from the session's master address with
// no credential: the playlists and segments as served are a stream a player
// decodes from end to end.
func TestFFmpegPlaysALiveSessionThroughTheRouterDB(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	dir := t.TempDir()
	encode := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2",
		"-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "-hls_segment_filename", filepath.Join(dir, "seg_%06d.ts"),
		filepath.Join(dir, "index.m3u8"))
	if out, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	f := newDeliveryRoute(t, directory{dir: dir})
	session := f.startSession("tv")
	url := f.url + session.MasterURL

	probe := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", url)
	out, err := probe.Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	if codecs := strings.Fields(string(out)); !strings.Contains(string(out), "h264") || !strings.Contains(string(out), "aac") {
		t.Fatalf("ffprobe found %v", codecs)
	}
	play := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-v", "error", "-i", url, "-f", "null", "-")
	var stderr bytes.Buffer
	play.Stderr = &stderr
	if err := play.Run(); err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg decoding the session: %v\n%s", err, stderr.String())
	}
	if got := f.get(http.MethodGet, session.MasterURL); got.status != http.StatusOK {
		t.Fatalf("after playing: %d", got.status)
	}
}

// TestALiveSessionLosesItsWindowWhenItsProfileIsRestrictedDB: an adult
// profile watches with a 30-minute window; a restricted program aired
// just before the permitted one now on air. The profile is given a G limit:
// it may still watch what is on air, so the session goes on, but from its
// next fetch it is served the live edge only, and the segments behind it
// are not served.
func TestALiveSessionLosesItsWindowWhenItsProfileIsRestrictedDB(t *testing.T) {
	f := newDeliveryRoute(t, &livetvfake.Packager{})
	ctx := t.Context()
	repo := tv.NewRepository(f.pool)
	now := time.Now().UTC()
	for _, program := range []tv.Program{
		{ChannelID: f.channelID, StartAt: now.Add(-30 * time.Minute), EndAt: now.Add(-time.Minute), Title: "earlier", Rating: "R", Origin: tv.ProgramOriginXMLTV},
		{ChannelID: f.channelID, StartAt: now.Add(-time.Minute), EndAt: now.Add(time.Hour), Title: "on air", Rating: "G", Origin: tv.ProgramOriginXMLTV},
	} {
		if _, err := repo.CreateProgram(ctx, program); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.settings.Set(ctx, tv.SettingTimeshiftWindowSeconds, "1800"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, tv.SettingTimeshiftWindowSeconds)
	})
	f.eventually("the 30-minute window offered", func() bool {
		answer, err := liveTVOfProcess.Access.LiveAccess(ctx, access.Scope{UserID: f.userID, ProfileID: f.profile}, f.channelID, time.Now())
		return err == nil && answer.Timeshift == 30*time.Minute
	})
	session := f.startSession("tv")
	if session.TimeshiftWindowSeconds != 1800 {
		t.Fatalf("the session's window: %d s", session.TimeshiftWindowSeconds)
	}
	base := strings.TrimSuffix(session.MasterURL, livetv.MasterName)
	behind := base + "e/1/seg_000001.ts"
	if got := f.get(http.MethodGet, behind); got.status != http.StatusOK {
		t.Fatalf("a segment 28 s behind live before the limit: %d", got.status)
	}

	f.exec(`UPDATE user_profiles SET max_content_rating = 'G' WHERE id = $1`, f.profile)
	f.eventually("the window cut to the live edge", func() bool { return f.get(http.MethodGet, behind).status == http.StatusNotFound })
	if media := f.get(http.MethodGet, base+"e/1/"+livetv.MediaName); media.status != http.StatusOK || strings.Contains(media.body, "seg_000001.ts") {
		t.Fatalf("the playlist after the limit: %+v", media)
	}
	if got := f.get(http.MethodGet, session.MasterURL); got.status != http.StatusOK {
		t.Fatalf("the session ended though what is on air is permitted: %d", got.status)
	}
	held, err := liveTVOfProcess.SessionStore.Get(ctx, string(session.ID))
	if err != nil || held.Timeshift != 0 {
		t.Fatalf("the session after the limit: %v, window %v", err, held.Timeshift)
	}
}

// TestALiveSessionOfAnAPIKeyEndsWithItsKeyDB: a session started with an
// API key has no login session; it is delivered while the key exists, and
// deleting the key ends it at a fetch within four seconds.
func TestALiveSessionOfAnAPIKeyEndsWithItsKeyDB(t *testing.T) {
	f := newDeliveryRoute(t, &livetvfake.Packager{})
	key, err := auth.NewAPIKeyRepository(f.pool).Create(t.Context(), f.userID, "live", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.token = key.Key
	session := f.startSession("tv")
	if reason := f.endsAfter(session, "the key deleted", func() {
		f.exec(`DELETE FROM api_keys WHERE id = $1`, key.ID)
	}); reason != livetv.EndSignedOut {
		t.Fatalf("a deleted key ended the session as %q", reason)
	}
}

// TestLiveDeliveryRefusalsAreProblemsThroughTheRouterDB: each refusal the
// handler names reaches the player as its problem document, keeps the
// delivery Cache-Control, and is logged with its error code: an unknown
// grant, a retired epoch, a channel the profile may no longer watch.
func TestLiveDeliveryRefusalsAreProblemsThroughTheRouterDB(t *testing.T) {
	var logs bytes.Buffer
	var logMu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&logs, &logMu}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f := newDeliveryRoute(t, &livetvfake.Packager{})
	session := f.startSession("tv")
	base := strings.TrimSuffix(session.MasterURL, livetv.MasterName)
	held, err := liveTVOfProcess.SessionStore.Get(t.Context(), string(session.ID))
	if err != nil {
		t.Fatal(err)
	}
	rendition, err := liveTVOfProcess.Hub.Rendition(held.IngestID)
	if err != nil {
		t.Fatal(err)
	}
	rendition.(*livetvfake.Rendition).Restart()
	problemOf := func(path, want string, status int) {
		t.Helper()
		got := f.get(http.MethodGet, path)
		var problem apiv2.Problem
		_ = json.Unmarshal([]byte(got.body), &problem)
		if got.status != status || !strings.HasSuffix(problem.Type, "/"+want) || got.header.Get(livetv.DeliveryRefusalHeader) != "" ||
			got.header.Get("Cache-Control") != livetv.DeliveryCache {
			t.Errorf("%s: %d %q %v, want %d %s", want, got.status, problem.Type, got.header, status, want)
		}
	}
	problemOf(base+"e/1/"+livetv.MediaName, "tv_epoch_retired", http.StatusGone)
	problemOf(livetv.DeliveryPrefix+strings.Repeat("Q", 91)+"/"+livetv.MasterName, "not_found", http.StatusNotFound)
	if status := f.call(http.MethodDelete, "/tv/sessions/"+string(session.ID), "", nil); status != http.StatusNoContent {
		t.Fatalf("stop: %d", status)
	}
	problemOf(session.MasterURL, "tv_session_ended", http.StatusGone)

	logMu.Lock()
	written := logs.String()
	logMu.Unlock()
	for _, code := range []string{"tv_epoch_retired", "not_found", "tv_session_ended"} {
		if !strings.Contains(written, "operation_id=getTVLive") || !strings.Contains(written, "error_code="+code) {
			t.Errorf("no delivery request was logged with error_code=%s", code)
		}
	}
}

// TestStalledLiveSegmentsAreLetGoThroughTheRouterDB: through the server's
// router and its writers, a session's stalled segment fetches are bounded,
// and each is let go after the segment write timeout, so the session is
// served again while those players still hold their connections.
func TestStalledLiveSegmentsAreLetGoThroughTheRouterDB(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:4.0,\nseg_000001.ts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A gigabyte, sparse: more than any socket buffer takes.
	segment, err := os.Create(filepath.Join(dir, "seg_000001.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := segment.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	_ = segment.Close()
	f := newDeliveryRoute(t, directory{dir: dir})
	handler, ok := liveTVOfProcess.Delivery.(*delivery.Handler)
	if !ok {
		t.Fatalf("the delivery part is %T", liveTVOfProcess.Delivery)
	}
	// Long enough for the stalled fetches to overlap however slowly they
	// arrive (each is let go this long after it starts); short beside the
	// server's write timeout.
	handler.SegmentWriteTimeout = 4 * time.Second
	session := f.startSession("tv")
	path := strings.TrimSuffix(session.MasterURL, livetv.MasterName) + "e/1/seg_000001.ts"
	status := func() int {
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+path, nil)
		response, err := f.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	for range delivery.MaxSegmentFetches {
		conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: silo.example.test\r\n\r\n", path); err != nil {
			t.Fatal(err)
		}
		// Its status line, and then nothing: the fetch is being written
		// when the next one starts.
		var code int
		if _, err := fmt.Fscanf(conn, "HTTP/1.1 %d", &code); err != nil || code != http.StatusOK {
			t.Fatalf("a stalled fetch: %d %v", code, err)
		}
	}
	if code := status(); code != http.StatusServiceUnavailable {
		t.Fatalf("a fetch past the bound: %d, want 503", code)
	}
	f.eventually("the stalled fetches let go", func() bool { return status() == http.StatusOK })
}
