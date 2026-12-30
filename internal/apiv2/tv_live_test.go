package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeTVLive is the viewer's live service over the contract's fakes: every
// profile may watch the channels in live, and no other.
type fakeTVLive struct {
	*livetvfake.Sessions
	live     []string
	released []string
}

type liveChannels []string

func (c liveChannels) LiveAccess(_ context.Context, _ access.Scope, channelID string, _ time.Time) (livetv.LiveAccess, error) {
	if !slices.Contains(c, channelID) {
		return livetv.LiveAccess{}, livetv.ErrNotFound
	}
	return livetv.LiveAccess{SourceID: "source-1", Timeshift: 30 * time.Minute, ProgramID: "prog-" + channelID, AccessRevision: "r1"}, nil
}

func newFakeTVLive(sourceLimit int, channels ...string) *fakeTVLive {
	sessions := livetvfake.NewSessions(livetvfake.NewHub(sourceLimit, 0), liveChannels(channels))
	sessions.Store.Now = func() time.Time { return fakeTVTime }
	return &fakeTVLive{Sessions: sessions, live: channels}
}

func (f *fakeTVLive) viewer(scope access.Scope) livetv.Viewer {
	return livetv.Viewer{Scope: scope}
}

func (f *fakeTVLive) StartTVLiveSession(ctx context.Context, scope access.Scope, req livetv.StartRequest) (livetv.Session, error) {
	req.Viewer.Scope = scope
	if req.InstallationID != "install-1" {
		return livetv.Session{}, livetv.ErrInstallationChanged
	}
	return f.Start(ctx, req)
}

func (f *fakeTVLive) TVLiveSession(ctx context.Context, scope access.Scope, id string, _ time.Duration) (livetv.Session, error) {
	return f.Get(ctx, f.viewer(scope), id)
}

func (f *fakeTVLive) HeartbeatTVLiveSession(ctx context.Context, scope access.Scope, id string, beat livetv.Beat) (livetv.Session, error) {
	return f.Heartbeat(ctx, f.viewer(scope), id, beat)
}

func (f *fakeTVLive) StopTVLiveSession(ctx context.Context, scope access.Scope, id string, release bool) error {
	if release {
		f.released = append(f.released, id)
		return f.Release(ctx, f.viewer(scope), id)
	}
	return f.Stop(ctx, f.viewer(scope), id)
}

func tvLiveHandler(t *testing.T, live TVLiveService) http.Handler {
	t.Helper()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled, settings.LiveEnabled = true, true
	deps.TV, deps.TVLive = fakeTV{settings: settings, liveReady: live != nil}, live
	deps.Now = func() time.Time { return fakeTVTime }
	return newTestHandler(t, deps)
}

func liveStartBody(attempt, replace string) string {
	body := `{"installation_id":"install-1","player_instance_id":"player-1","attempt_id":"` + attempt + `","client_capabilities":{}`
	if replace != "" {
		body += `,"replace_session_id":"` + replace + `"`
	}
	return body + "}"
}

// TestTVLiveSessionRoutes pins the viewer's live routes over the fakes: a
// start answers the session with its master playlist, a repeat of the
// attempt answers the same session, a channel switch at the source's limit
// releases first, a full source answers the limit and its scope, a
// heartbeat extends, a stop ends, and nothing the profile may not watch is
// told apart from what does not exist.
func TestTVLiveSessionRoutes(t *testing.T) {
	live := newFakeTVLive(1, "ch-a", "ch-b")
	h := tvLiveHandler(t, live)
	post := func(path, body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, Prefix+path, body, tvTestViewer)
	}

	rec := post("/tv/channels/ch-a/session", liveStartBody("try-1", ""))
	var session TVLiveSession
	decodeBody(t, rec.Body, &session)
	if rec.Code != http.StatusCreated || session.Mode != "live" || session.State != "ready" || session.ChannelID != "ch-a" ||
		session.HeartbeatIntervalSeconds != 15 || session.TimeshiftWindowSeconds != 1800 ||
		!strings.HasPrefix(session.MasterURL, livetv.DeliveryPrefix) || !strings.HasSuffix(session.MasterURL, "/"+livetv.MasterName) ||
		session.Inventory.Captions == nil || rec.Header().Get("Location") != Prefix+"/tv/sessions/"+string(session.ID) {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	var again TVLiveSession
	decodeBody(t, post("/tv/channels/ch-a/session", liveStartBody("try-1", "")).Body, &again)
	if again.ID != session.ID || len(live.Hub.Ingests()) != 1 {
		t.Fatalf("a repeat of the attempt made session %s beside %s", again.ID, session.ID)
	}

	// The source serves one stream: a second channel is refused, and a
	// switch to it gives the first one up.
	rec = post("/tv/channels/ch-b/session", liveStartBody("try-2", ""))
	problem := requireProblem(t, rec, TypeTVStreamLimitReached)
	if len(problem.Errors) != 1 || problem.Errors[0].Code != "source" || problem.Errors[0].Location != "path.channel_id" {
		t.Fatalf("a full source = %s; want the scope source", rec.Body.String())
	}
	rec = post("/tv/channels/ch-b/session", liveStartBody("try-3", string(session.ID)))
	var switched TVLiveSession
	decodeBody(t, rec.Body, &switched)
	if rec.Code != http.StatusCreated || switched.ChannelID != "ch-b" {
		t.Fatalf("a switch at the limit = %d %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, post("/tv/sessions/"+string(session.ID)+"/heartbeat", `{"is_paused":false}`), TypeTVSessionEnded)
	var replaced TVLiveSession
	decodeBody(t, do(t, h, http.MethodGet, Prefix+"/tv/sessions/"+string(session.ID), "", tvTestViewer).Body, &replaced)
	if replaced.State != "ended" || replaced.EndReason != "replaced" || replaced.MasterURL != "" {
		t.Fatalf("the replaced session reads %+v; want ended, replaced, and no master playlist", replaced)
	}

	rec = post("/tv/sessions/"+string(switched.ID)+"/heartbeat", `{"is_paused":true}`)
	var beat TVLiveSession
	decodeBody(t, rec.Body, &beat)
	if rec.Code != http.StatusOK || beat.State != "ready" || beat.MasterURL != switched.MasterURL {
		t.Fatalf("heartbeat = %d %s", rec.Code, rec.Body.String())
	}
	for _, query := range []string{"?release=true", ""} { // stopping twice is the same answer
		if rec := do(t, h, http.MethodDelete, Prefix+"/tv/sessions/"+string(switched.ID)+query, "", tvTestViewer); rec.Code != http.StatusNoContent {
			t.Fatalf("stop = %d %s", rec.Code, rec.Body.String())
		}
	}
	if !slices.Equal(live.released, []string{string(switched.ID)}) {
		t.Errorf("released %v", live.released)
	}
	if len(live.Hub.Ingests()) != 0 {
		t.Errorf("after the stop %d ingests run", len(live.Hub.Ingests()))
	}
}

// HDR kinds are a list that grows: a player names those it shows, and a server
// that does not know one ignores it.
func TestALiveStartTakesDynamicRangesItDoesNotKnow(t *testing.T) {
	live := &askedTVLive{fakeTVLive: newFakeTVLive(1, "ch-a")}
	body := strings.Replace(liveStartBody("try-1", ""), `"client_capabilities":{}`, `"client_capabilities":{"video_codecs":["hevc"],"dynamic_ranges":["dolby_vision","hlg"]}`, 1)
	rec := do(t, tvLiveHandler(t, live), http.MethodPost, Prefix+"/tv/channels/ch-a/session", body, tvTestViewer)
	if rec.Code != http.StatusCreated {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	if caps := live.asked.Capabilities; !slices.Contains(caps.DynamicRanges, livetv.DynamicRangeHLG) || !slices.Contains(caps.VideoCodecs, livetv.VideoHEVC) {
		t.Errorf("the session was started with %+v", caps)
	}
}

// A player that begins on little says so when it starts, and asks to be answered
// once the channel is ready.
func TestAQuickStartReachesTheSessions(t *testing.T) {
	live := &askedTVLive{fakeTVLive: newFakeTVLive(1, "ch-a")}
	h := tvLiveHandler(t, live)
	body := strings.Replace(liveStartBody("try-1", ""), `"client_capabilities":{}`, `"client_capabilities":{"quick_start":true}`, 1)
	rec := do(t, h, http.MethodPost, Prefix+"/tv/channels/ch-a/session", body, tvTestViewer)
	if rec.Code != http.StatusCreated || !live.asked.Capabilities.QuickStart {
		t.Fatalf("start = %d %s, asked %+v", rec.Code, rec.Body.String(), live.asked.Capabilities)
	}
	var session TVLiveSession
	decodeBody(t, rec.Body, &session)
	path := Prefix + "/tv/sessions/" + string(session.ID)
	for query, want := range map[string]time.Duration{"": 0, "?wait_seconds=10": 10 * time.Second} {
		if rec := do(t, h, http.MethodGet, path+query, "", tvTestViewer); rec.Code != http.StatusOK || live.waited != want {
			t.Errorf("a read with %q = %d, held for %v; want %v", query, rec.Code, live.waited, want)
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, path+"?wait_seconds=11", "", tvTestViewer), TypeValidationFailed)
}

// askedTVLive keeps the last start it was asked for, and how long the last read
// was to be held.
type askedTVLive struct {
	*fakeTVLive
	asked  livetv.StartRequest
	waited time.Duration
}

func (f *askedTVLive) TVLiveSession(ctx context.Context, scope access.Scope, id string, wait time.Duration) (livetv.Session, error) {
	f.waited = wait
	return f.fakeTVLive.TVLiveSession(ctx, scope, id, wait)
}

func (f *askedTVLive) StartTVLiveSession(ctx context.Context, scope access.Scope, req livetv.StartRequest) (livetv.Session, error) {
	f.asked = req
	return f.fakeTVLive.StartTVLiveSession(ctx, scope, req)
}

// TestTVLiveSessionRefusals pins what the session routes refuse, each with
// its own problem.
func TestTVLiveSessionRefusals(t *testing.T) {
	h := tvLiveHandler(t, newFakeTVLive(2, "ch-a", "ch-b"))
	post := func(path, body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, Prefix+path, body, tvTestViewer)
	}
	if rec := post("/tv/channels/ch-a/session", liveStartBody("try-1", "")); rec.Code != http.StatusCreated {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	for name, tc := range map[string]struct {
		path, body string
		want       ProblemType
	}{
		"a channel that is not live or not the profile's": {"/tv/channels/ch-zzz/session", liveStartBody("try-9", ""), TypeNotFound},
		"another installation":                            {"/tv/channels/ch-a/session", strings.Replace(liveStartBody("try-9", ""), "install-1", "install-2", 1), TypePlaybackInstallationChanged},
		"no attempt id":                                   {"/tv/channels/ch-a/session", `{"installation_id":"install-1","player_instance_id":"p","client_capabilities":{}}`, TypeValidationFailed},
		"a codec the contract does not name":              {"/tv/channels/ch-a/session", strings.Replace(liveStartBody("try-9", ""), `"client_capabilities":{}`, `"client_capabilities":{"video_codecs":["av1"]}`, 1), TypeValidationFailed},
		"a session that does not exist":                   {"/tv/sessions/nope/heartbeat", `{"is_paused":false}`, TypeNotFound},
		"an attempt id reused for another channel":        {"/tv/channels/ch-b/session", liveStartBody("try-1", ""), TypeIdempotencyConflict},
	} {
		if rec := post(tc.path, tc.body); rec.Code != tc.want.Status {
			t.Errorf("%s: %d %s; want %d", name, rec.Code, rec.Body.String(), tc.want.Status)
		} else {
			requireProblem(t, rec, tc.want)
		}
	}
}

// liveOperations are the operations that need the live core.
func liveOperations() []Declared {
	var out []Declared
	for _, op := range DeclaredOperations() {
		switch {
		case strings.HasPrefix(op.Path, Prefix+"/tv/sessions/"), op.Path == Prefix+"/tv/channels/{channel_id}/session",
			strings.HasPrefix(op.Path, adminTV+"/sources"), strings.HasPrefix(op.Path, adminTV+"/guide-sources"),
			strings.HasPrefix(op.Path, adminTV+"/jobs/"), op.Path == adminTV+"/streams", strings.HasPrefix(op.Path, adminTV+"/live/"),
			strings.HasPrefix(op.Path, adminTV) && (strings.HasSuffix(op.Path, "/guide") || strings.HasSuffix(op.Path, "/delay")):
			out = append(out, op)
		}
	}
	return out
}

// TestLiveOperationsAnswerNotAvailable pins what a server without the live
// core answers: every live operation is registered, so the contract and the
// generated clients have it, and every one answers 501 before it reads its
// body. A later live operation that forgets the check fails here.
func TestLiveOperationsAnswerNotAvailable(t *testing.T) {
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled, settings.LiveEnabled = true, true
	deps.TV, deps.AdminTV = fakeTV{settings: settings}, newFakeAdminTV()
	h := newTestHandler(t, deps)
	ops := liveOperations()
	if len(ops) != 34 {
		t.Fatalf("%d live operations are declared, want 34: 4 for a viewer's session, 15 for sources, 9 for guide sources and mapping, a job, the stream list, the live history and its summary, and how channels play with the delay set for one", len(ops))
	}
	for _, op := range ops {
		path := strings.NewReplacer("{channel_id}", "ch-1", "{session_id}", "s1", "{source_id}", "src-1", "{guide_source_id}", "g1", "{job_id}", "j1").Replace(op.Path)
		headers := with(actingRequestAdmin, "If-Match", "*")
		if !strings.HasPrefix(op.Path, adminTV) {
			headers = tvTestViewer
		}
		body := ""
		if op.Method != http.MethodGet && op.Method != http.MethodDelete {
			body = "{}"
		}
		rec := do(t, h, op.Method, path, body, headers)
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s without the live core: %d %s; want 501", op.OperationID, rec.Code, rec.Body.String())
			continue
		}
		requireProblem(t, rec, TypeCapabilityUnsupported)
	}
	// The capability lists live only when the core is there and turned on.
	modes := func(liveReady, liveEnabled bool) []string {
		t.Helper()
		settings.LiveEnabled = liveEnabled
		deps := fixtureDeps()
		deps.TV = fakeTV{settings: settings, liveReady: liveReady}
		var doc TVCapabilities
		decodeBody(t, do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/tv/capabilities", "", tvTestViewer).Body, &doc)
		// Without live channels there is no HEVC to declare either.
		if live := slices.Contains(doc.SupportedModes, "live"); doc.LiveHEVC != live {
			t.Errorf("live_hevc is %v with supported_modes %v", doc.LiveHEVC, doc.SupportedModes)
		}
		return doc.SupportedModes
	}
	if got := modes(true, true); !slices.Equal(got, []string{"scheduled", "live"}) {
		t.Errorf("with the live core on, supported_modes = %v", got)
	}
	// A granted app can tune scheduled channels but cannot manage a
	// live session shared by the profile across devices.
	deps.TV = fakeTV{settings: settings, liveReady: true}
	app := with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")
	var doc TVCapabilities
	decodeBody(t, do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/tv/capabilities", "", app).Body, &doc)
	if doc.Allowed == nil || !*doc.Allowed || !slices.Equal(doc.SupportedModes, []string{"scheduled"}) || doc.TimeshiftWindowSeconds != 0 {
		t.Errorf("granted app TV capabilities = %+v, want scheduled alone", doc)
	}
	for _, off := range [][2]bool{{false, true}, {true, false}} {
		if got := modes(off[0], off[1]); !slices.Equal(got, []string{"scheduled"}) {
			t.Errorf("live core ready %t, live enabled %t: supported_modes = %v, want scheduled alone", off[0], off[1], got)
		}
	}
}

const liveTestAddress = "http://stream.example.test/account-7/secret-9/list"

func adminTVLiveHandler(t *testing.T) (http.Handler, *livetvfake.Admin) {
	t.Helper()
	admin := livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist, Channels: []livetv.LineupChannel{
		{Key: "num:1", KeyMethod: livetv.KeyNumber, Name: "One", Number: "1", GuideID: "one.example", Locator: livetv.NewSecret(liveTestAddress + "/1.ts")},
		{Key: "num:2", KeyMethod: livetv.KeyNumber, Name: "Two", Number: "2", Locator: livetv.NewSecret(liveTestAddress + "/2.ts")},
	}, Tuners: []livetv.DiscoveredTuner{{DeviceID: "10AB20CD", Model: "Tuner", TunerCount: 2, BaseURL: livetv.NewSecret("http://192.0.2.10")}}})
	admin.Document = livetvfake.GuideDocument{Channels: []livetv.GuideChannel{{Key: "one.example", DisplayNames: []string{"One"}}}}
	deps := fixtureDeps()
	deps.AdminTV, deps.AdminTVSources, deps.AdminTVGuide, deps.AdminTVStreams, deps.AdminTVJobs = newFakeAdminTV(), admin, admin, admin, admin.Jobs
	return newTestHandler(t, deps), admin
}

// finishedTVJob reads a job until it is no longer queued or running.
func finishedTVJob(t *testing.T, h http.Handler, id ID) AdminTVJob {
	t.Helper()
	return finishedTVJobAs(t, h, id, actingRequestAdmin)
}

// finishedTVJobAs is finishedTVJob for the caller headers say.
func finishedTVJobAs(t *testing.T, h http.Handler, id ID, headers map[string]string) AdminTVJob {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		var job AdminTVJob
		rec := do(t, h, http.MethodGet, adminTV+"/jobs/"+string(id), "", headers)
		decodeBody(t, rec.Body, &job)
		if rec.Code != http.StatusOK {
			t.Fatalf("job read = %d", rec.Code)
		}
		if job.State != "queued" && job.State != "running" {
			return job
		}
		select {
		case <-deadline:
			t.Fatalf("job %s is still %s", id, job.State)
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// TestAdminTVSourceRoutes pins the admin source routes over the fakes: a
// source is created turned off, no answer carries its address, a write
// takes the validator, a test and a discovery return no address, and a
// refresh answers a job and fills the source's channels.
func TestAdminTVSourceRoutes(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	var bodies []string
	send := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		rec := do(t, h, method, adminTV+path, body, headers)
		bodies = append(bodies, rec.Body.String())
		return rec
	}
	rec := send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Antenna","playlist":{"url":"`+liveTestAddress+`","headers":{"Authorization":"Bearer token-5"}},"stream_limit":2}`, actingRequestAdmin)
	var source AdminTVSource
	decodeBody(t, bytes.NewBufferString(bodies[len(bodies)-1]), &source)
	if rec.Code != http.StatusCreated || source.Kind != "playlist" || source.Enabled || !source.ConfigPresent || source.StreamLimit != 2 ||
		source.Status != "never_refreshed" || source.NumberMode != "source" || source.RefreshIntervalSeconds != 21600 || rec.Header().Get("ETag") != source.ETag {
		t.Fatalf("create = %d %s", rec.Code, bodies[len(bodies)-1])
	}
	stored, _, err := admin.Config(t.Context(), string(source.ID))
	if err != nil || stored.Playlist == nil || stored.Playlist.Location.URL.Reveal() != liveTestAddress || stored.Playlist.Headers["Authorization"].Reveal() != "Bearer token-5" {
		t.Fatalf("the service was given %+v, %v; want the address and header it was sent", stored, err)
	}
	path := "/sources/" + string(source.ID)

	if rec := send(http.MethodGet, path+"/groups?q="+strings.Repeat("é", 101), "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "query.q") || !strings.Contains(rec.Body.String(), "out_of_range") {
		t.Errorf("overlong group search = %d %s, want 422 at query.q", rec.Code, rec.Body.String())
	}

	if rec := send(http.MethodPatch, path, `{"enabled":true}`, actingRequestAdmin); rec.Code != http.StatusPreconditionRequired {
		t.Errorf("a write without If-Match = %d, want 428", rec.Code)
	}
	if rec := send(http.MethodPatch, path, `{"enabled":true}`, with(actingRequestAdmin, "If-Match", `"stale"`)); rec.Code != http.StatusPreconditionFailed {
		t.Errorf("a write with a stale validator = %d, want 412", rec.Code)
	}
	rec = send(http.MethodPatch, path, `{"enabled":true,"name":"Roof antenna"}`, with(actingRequestAdmin, "If-Match", source.ETag))
	var updated AdminTVSource
	decodeBody(t, bytes.NewBufferString(bodies[len(bodies)-1]), &updated)
	if rec.Code != http.StatusOK || !updated.Enabled || updated.Name != "Roof antenna" || updated.ETag == source.ETag {
		t.Fatalf("update = %d %s", rec.Code, bodies[len(bodies)-1])
	}

	// A source is read from one address: none, two, or a tuner beside a
	// playlist is refused, on create, on an edit and on a draft's test.
	for name, body := range map[string]string{
		"no address":         `{"kind":"playlist","name":"x","playlist":{}}`,
		"two addresses":      `{"kind":"playlist","name":"x","playlist":{"url":"` + liveTestAddress + `","file":"a.txt"}}`,
		"a tuner unnamed":    `{"kind":"tuner","name":"x","tuner":{}}`,
		"tuner and playlist": `{"kind":"tuner","name":"x","tuner":{"device_id":"10AB20CD"},"playlist":{"file":"a.txt"}}`,
	} {
		requireProblem(t, send(http.MethodPost, "/sources", body, actingRequestAdmin), TypeValidationFailed)
		requireProblem(t, send(http.MethodPost, "/sources/test", body, actingRequestAdmin), TypeValidationFailed)
		if name != "a tuner unnamed" && name != "tuner and playlist" {
			requireProblem(t, send(http.MethodPatch, path, strings.Replace(body, `"kind":"playlist","name":"x",`, "", 1), with(actingRequestAdmin, "If-Match", updated.ETag)), TypeValidationFailed)
		}
	}
	// An edit that names no address keeps the stored one, headers included.
	if kept, _, err := admin.Config(t.Context(), string(source.ID)); err != nil || kept.Playlist == nil || kept.Playlist.Location.URL.Reveal() != liveTestAddress || kept.Playlist.Headers["Authorization"].Reveal() != "Bearer token-5" {
		t.Fatalf("an edit of the name and the switch left %+v, %v", kept, err)
	}

	adminTVSourceActions(t, h, send, &bodies, source, path)

	// Nothing any route answered holds a part of an address or a header, but
	// for where the address is: its scheme and host, in the one field for it.
	for _, body := range bodies {
		body = strings.ReplaceAll(body, `"address_origin":"http://stream.example.test"`, "")
		for _, secret := range []string{"stream.example", "account-7", "secret-9", "token-5", "192.0.2.10"} {
			if strings.Contains(body, secret) {
				t.Errorf("an answer holds %q: %s", secret, body)
			}
		}
	}
}

// adminTVSourceActions walks the routes that act on a stored source: test,
// discovery, refresh and its job, the channel list, and delete.
func adminTVSourceActions(t *testing.T, h http.Handler, send func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder, all *[]string, source AdminTVSource, path string) {
	t.Helper()
	star := with(actingRequestAdmin, "If-Match", "*")
	last := func() *bytes.Buffer { return bytes.NewBufferString((*all)[len(*all)-1]) }
	var rec *httptest.ResponseRecorder
	var tested AdminTVSourceTestResult
	rec = send(http.MethodPost, "/sources/test", `{"kind":"playlist","playlist":{"url":"`+liveTestAddress+`"}}`, actingRequestAdmin)
	decodeBody(t, last(), &tested)
	if rec.Code != http.StatusOK || !tested.OK || tested.ChannelCount != 2 || tested.Rejected == nil {
		t.Fatalf("test of a draft = %d %s", rec.Code, last().String())
	}
	if rec := send(http.MethodPost, path+"/test", "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Errorf("test of the stored source = %d %s", rec.Code, last().String())
	}
	var tuners Collection[AdminTVDiscoveredTuner]
	send(http.MethodPost, "/sources/tuner/discover", "", actingRequestAdmin)
	decodeBody(t, last(), &tuners)
	if len(tuners.Items) != 1 || tuners.Items[0].DeviceID != "10AB20CD" || tuners.Items[0].TunerCount != 2 {
		t.Fatalf("discover = %s", last().String())
	}

	var job AdminTVJob
	rec = send(http.MethodPost, path+"/refresh", "", actingRequestAdmin)
	decodeBody(t, last(), &job)
	if rec.Code != http.StatusAccepted || job.Kind != "source_refresh" || job.TargetID != source.ID || job.ID == "" ||
		rec.Header().Get("Location") != adminTV+"/jobs/"+string(job.ID) || (rec.Header().Get("Retry-After") == "") != job.Terminal {
		t.Fatalf("refresh = %d %v %s", rec.Code, rec.Header(), last().String())
	}
	if job = finishedTVJob(t, h, job.ID); job.State != "succeeded" || !job.Terminal || job.Refresh == nil || job.Refresh.Added != 2 || job.FinishedAt == nil {
		t.Fatalf("the refresh job ended %+v", job)
	}
	// Once ended it says no time to poll again, and is not answered twice.
	rec = send(http.MethodGet, "/jobs/"+string(job.ID), "", actingRequestAdmin)
	if tag := rec.Header().Get("ETag"); rec.Header().Get("Retry-After") != "" ||
		send(http.MethodGet, "/jobs/"+string(job.ID), "", with(actingRequestAdmin, "If-None-Match", tag)).Code != http.StatusNotModified {
		t.Errorf("a finished job: headers %v; want no Retry-After and a validator that answers 304", rec.Header())
	}
	requireProblem(t, send(http.MethodGet, "/jobs/nope", "", actingRequestAdmin), TypeNotFound)
	var channels Collection[AdminTVSourceChannel]
	send(http.MethodGet, path+"/channels", "", actingRequestAdmin)
	decodeBody(t, last(), &channels)
	if len(channels.Items) != 2 || channels.Items[0].Name != "One" || channels.Items[0].GuideID != "one.example" ||
		channels.Items[0].Guide.Match != "none" || !channels.Items[0].Present {
		t.Fatalf("channels = %s", last().String())
	}
	// After a concurrent edit the channel may have left the page or the
	// filter. Read just that channel to recover its current validator.
	id := channels.Items[1].ChannelID
	send(http.MethodGet, path+"/channels?channel_id="+string(id), "", actingRequestAdmin)
	var current Collection[AdminTVSourceChannel]
	decodeBody(t, last(), &current)
	if len(current.Items) != 1 || current.Items[0].ChannelID != id || current.Items[0].ETag == "" {
		t.Errorf("lookup by channel id = %s", last().String())
	}
	send(http.MethodPost, path+"/groups/lookup", `{"groups":["","unknown"]}`, actingRequestAdmin)
	var found AdminTVSourceGroupLookupResult
	decodeBody(t, last(), &found)
	if len(found.Groups) != 1 || found.Groups[0].Name != "" || found.Groups[0].ChannelCount != 2 {
		t.Errorf("lookup of ungrouped channels = %s", last().String())
	}
	send(http.MethodGet, "/sources", "", actingRequestAdmin)
	send(http.MethodGet, path, "", actingRequestAdmin)
	send(http.MethodGet, "/streams", "", actingRequestAdmin)

	requireProblem(t, send(http.MethodGet, "/sources/nope", "", actingRequestAdmin), TypeNotFound)
	requireProblem(t, send(http.MethodPost, "/sources", `{"kind":"scheduled","name":"x"}`, actingRequestAdmin), TypeValidationFailed)
	if rec := send(http.MethodDelete, path, "", star); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, last().String())
	}
	requireProblem(t, send(http.MethodGet, path, "", actingRequestAdmin), TypeNotFound)

}

// TestAdminTVGuideRoutes pins the guide routes over the fakes: a guide
// source is created without its address being answered, a refresh lists the
// document's channels, and a channel's mapping is set by hand, turned off
// and given back to automatic matching under the channel's validator.
func TestAdminTVGuideRoutes(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	admin.Guide.Channels = []livetv.MappableChannel{{ID: "ch-1", Name: "Comedy"}}
	send := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		rec := do(t, h, method, adminTV+path, body, headers)
		if strings.Contains(rec.Body.String(), "secret-9") {
			t.Errorf("%s %s answers the address: %s", method, path, rec.Body.String())
		}
		return rec
	}
	requireProblem(t, send(http.MethodPost, "/guide-sources", `{"url":"`+liveTestAddress+`"}`, actingRequestAdmin), TypeValidationFailed)
	rec := send(http.MethodPost, "/guide-sources", `{"name":"Guide","url":"`+liveTestAddress+`"}`, actingRequestAdmin)
	var source AdminTVGuideSource
	decodeBody(t, rec.Body, &source)
	if rec.Code != http.StatusCreated || source.Enabled || !source.ConfigPresent || source.RefreshIntervalSeconds != 43200 || source.Status != "never_refreshed" {
		t.Fatalf("create = %d %+v", rec.Code, source)
	}
	path := "/guide-sources/" + string(source.ID)
	rec = send(http.MethodPatch, path, `{"enabled":true}`, with(actingRequestAdmin, "If-Match", source.ETag))
	var updated AdminTVGuideSource
	decodeBody(t, rec.Body, &updated)
	if rec.Code != http.StatusOK || !updated.Enabled || !updated.ConfigPresent {
		t.Fatalf("update = %d %+v", rec.Code, updated)
	}
	if stored, generation, _ := admin.Guide.Config(t.Context(), string(source.ID)); generation != 1 || stored.Location.URL.Reveal() != liveTestAddress {
		t.Errorf("an edit that names no address replaced it: generation %d", generation)
	}
	adminTVGuideAddressEdits(t, send, admin, path, string(source.ID), updated.ETag)

	admin.Document.Channels = append(admin.Document.Channels, livetv.GuideChannel{Key: "two.example", DisplayNames: []string{"Two"}}, livetv.GuideChannel{Key: "three.example", DisplayNames: []string{"Three"}})
	var job AdminTVJob
	rec = send(http.MethodPost, path+"/refresh", "", actingRequestAdmin)
	decodeBody(t, rec.Body, &job)
	if rec.Code != http.StatusAccepted || job.Kind != "guide_refresh" || job.TargetID != source.ID {
		t.Fatalf("refresh = %d %+v", rec.Code, job)
	}
	if job = finishedTVJob(t, h, job.ID); job.State != "succeeded" || job.Publish == nil || job.Publish.Channels != 3 {
		t.Fatalf("the guide refresh job ended %+v", job)
	}
	adminTVGuideChannelPages(t, send, path)
	adminTVGuideSuggestions(t, send, admin)

	star := with(actingRequestAdmin, "If-Match", "*")
	for body, want := range map[string]string{
		`{"match":"override","guide_source_id":"` + string(source.ID) + `","channel_key":"one.example","placeholder_seconds":1800}`: "override one.example 1800",
		`{"match":"off"}`:  "off  3600",
		`{"match":"auto"}`: "none  3600",
	} {
		rec := send(http.MethodPut, "/channels/ch-1/guide", body, star)
		var channel AdminTVSourceChannel
		decodeBody(t, rec.Body, &channel)
		got := channel.Guide.Match + " " + channel.Guide.ChannelKey + " " + strings.TrimSuffix(time.Duration(channel.Guide.PlaceholderSeconds*1e9).String(), "m0s")
		if rec.Code != http.StatusOK || channel.ChannelID != "ch-1" || got != strings.NewReplacer(" 1800", " 30", " 3600", " 1h0").Replace(want) {
			t.Errorf("mapping %s = %d %s (%s)", body, rec.Code, rec.Body.String(), got)
		}
	}
	requireProblem(t, send(http.MethodPut, "/channels/ch-1/guide", `{"match":"override"}`, star), TypeValidationFailed)
	requireProblem(t, send(http.MethodPut, "/channels/ch-404/guide", `{"match":"off"}`, star), TypeNotFound)
	if rec := send(http.MethodPut, "/channels/ch-1/guide", `{"match":"off"}`, actingRequestAdmin); rec.Code != http.StatusPreconditionRequired {
		t.Errorf("a mapping write without If-Match = %d, want 428", rec.Code)
	}
	if rec := send(http.MethodDelete, path, "", star); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
}

// TestAdminTVGuideSourceScope pins the scope of a guide source on the wire:
// what an edit replaces, what is refused and at which member, and what the
// deletion of a live source leaves.
func TestAdminTVGuideSourceScope(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	send := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		return do(t, h, method, adminTV+path, body, headers)
	}
	var live [2]AdminTVSource
	for i := range live {
		rec := send(http.MethodPost, "/sources", fmt.Sprintf(`{"kind":"playlist","name":"List %d","playlist":{"file":"lists/%d.m3u"}}`, i, i), actingRequestAdmin)
		decodeBody(t, rec.Body, &live[i])
	}
	first, second := string(live[0].ID), string(live[1].ID)
	admin.Guide.Channels = []livetv.MappableChannel{{ID: "ch-1", SourceID: first, Name: "Comedy"}}

	var guide AdminTVGuideSource
	rec := send(http.MethodPost, "/guide-sources", `{"name":"Guide","enabled":true,"scope":"sources","source_ids":["`+second+`","`+first+`"]}`, actingRequestAdmin)
	decodeBody(t, rec.Body, &guide)
	if rec.Code != http.StatusCreated || guide.Scope != "sources" || !slices.Equal(guide.SourceIDs, []ID{live[0].ID, live[1].ID}) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	path, star := "/guide-sources/"+string(guide.ID), with(actingRequestAdmin, "If-Match", "*")
	for _, refused := range []struct{ body, at string }{
		{`{"source_ids":["` + first + `"]}`, "body.scope"},
		{`{"scope":"sources"}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":[]}`, "body.source_ids"},
		{`{"scope":"all","source_ids":["` + first + `"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":["` + first + `","` + first + `"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":["` + first + `","unknown"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":["` + tv.ScheduledSourceID + `"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":["` + strings.Repeat("x", 5000) + `"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":["a\u0000"]}`, "body.source_ids"},
		{`{"scope":"sources","source_ids":[""]}`, "body.source_ids[0]"},
		{`{"scope":"sources","source_ids":[null]}`, "body.source_ids[0]"},
		{`{"scope":"sources","source_ids":null}`, "body.source_ids"},
		{`{"scope":null}`, "body.scope"},
		{`{"scope":"some"}`, "body.scope"},
		{`{"scope":["all"]}`, "body.scope"},
	} {
		doc := requireProblem(t, send(http.MethodPatch, path, refused.body, star), TypeValidationFailed)
		if !slices.ContainsFunc(doc.Errors, func(e ProblemError) bool { return e.Location == refused.at }) {
			t.Errorf("%.80s was refused at %+v, want %s", refused.body, doc.Errors, refused.at)
		}
	}
	rec = send(http.MethodPatch, path, `{"scope":"sources","source_ids":["`+second+`"]}`, star)
	if decodeBody(t, rec.Body, &guide); rec.Code != http.StatusOK || !slices.Equal(guide.SourceIDs, []ID{live[1].ID}) {
		t.Fatalf("narrowed = %d %s", rec.Code, rec.Body.String())
	}
	pick := `{"match":"override","guide_source_id":"` + string(guide.ID) + `","channel_key":"one.example"}`
	requireProblemAt(t, requireProblem(t, send(http.MethodPut, "/channels/ch-1/guide", pick, star), TypeValidationFailed), "body.guide_source_id", "invalid")

	// The guide's validator moves with the list its body shows.
	etag := guide.ETag
	if rec = send(http.MethodDelete, "/sources/"+second, "", star); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	decodeBody(t, send(http.MethodGet, path, "", actingRequestAdmin).Body, &guide)
	if guide.Scope != "sources" || guide.SourceIDs == nil || len(guide.SourceIDs) != 0 || guide.ETag == etag {
		t.Errorf("after its last live source was deleted the guide is %+v", guide)
	}
	rec = send(http.MethodPatch, path, `{"scope":"all","source_ids":[]}`, star)
	if decodeBody(t, rec.Body, &guide); rec.Code != http.StatusOK || guide.Scope != "all" || guide.SourceIDs == nil {
		t.Errorf("back to every source = %d %+v", rec.Code, guide)
	}
}

type adminTVSend func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder

// adminTVGuideAddressEdits pins what a guide source's edit does with its
// address.
func adminTVGuideAddressEdits(t *testing.T, send adminTVSend, admin *livetvfake.Admin, path, id, etag string) {
	t.Helper()
	// Headers and the private-address switch are part of the address: sent
	// without one they are refused, not stored beside the old address and
	// not allowed to blank it. Two addresses are refused too.
	for _, body := range []string{`{"headers":{"X-Key":"k"}}`, `{"allow_private":true}`, `{"url":"` + liveTestAddress + `","file":"guide.xml"}`} {
		requireProblem(t, send(http.MethodPatch, path, body, with(actingRequestAdmin, "If-Match", etag)), TypeValidationFailed)
	}
	if stored, generation, _ := admin.Guide.Config(t.Context(), id); generation != 1 || stored.Location.URL.Reveal() != liveTestAddress {
		t.Errorf("a refused edit changed the address: generation %d", generation)
	}
	rec := send(http.MethodPatch, path, `{"file":"guide/guide.xml","headers":{"X-Key":"k"}}`, with(actingRequestAdmin, "If-Match", etag))
	if stored, generation, _ := admin.Guide.Config(t.Context(), id); rec.Code != http.StatusOK || generation != 2 || stored.Location.File != "guide/guide.xml" || !stored.Location.URL.IsZero() {
		t.Errorf("an edit that names a new address = %d, generation %d", rec.Code, generation)
	}
}

// adminTVGuideChannelPages pins the paged, searched list of a guide
// source's three channels.
func adminTVGuideChannelPages(t *testing.T, send adminTVSend, path string) {
	t.Helper()
	// The channel list is paged and searched: a guide file can name
	// thousands.
	var listed, rest, found Collection[AdminTVGuideChannel]
	decodeBody(t, send(http.MethodGet, path+"/channels?limit=2", "", actingRequestAdmin).Body, &listed)
	if len(listed.Items) != 2 || listed.Items[0].Key != "one.example" || listed.Page == nil || !listed.Page.HasMore {
		t.Fatalf("guide channels, first page = %+v", listed)
	}
	decodeBody(t, send(http.MethodGet, path+"/channels?limit=2&cursor="+listed.Page.NextCursor, "", actingRequestAdmin).Body, &rest)
	if len(rest.Items) != 1 || rest.Page == nil || rest.Page.HasMore || rest.Items[0].Key == listed.Items[0].Key || rest.Items[0].Key == listed.Items[1].Key {
		t.Fatalf("guide channels, second page = %+v after %+v", rest, listed)
	}
	decodeBody(t, send(http.MethodGet, path+"/channels?q=thr", "", actingRequestAdmin).Body, &found)
	if len(found.Items) != 1 || found.Items[0].Key != "three.example" {
		t.Fatalf("guide channels matching thr = %+v", found)
	}
	requireProblem(t, send(http.MethodGet, path+"/channels?cursor=nope", "", actingRequestAdmin), TypeInvalidCursor)
}

// adminTVGuideSuggestions pins a live channel's guide suggestions over the
// guide source's three channels ("One", "Two", "Three"): the one its guide
// id names first, then those whose names resemble its name; nothing for a
// name no guide channel resembles; and nothing mapped by asking.
func adminTVGuideSuggestions(t *testing.T, send adminTVSend, admin *livetvfake.Admin) {
	t.Helper()
	admin.Guide.Channels = append(admin.Guide.Channels, livetv.MappableChannel{ID: "ch-2", Name: "Two HD", GuideID: "THREE.example"},
		livetv.MappableChannel{ID: "ch-scheduled", SourceID: tv.ScheduledSourceID, Name: "Two"})
	keys := func(path string) []string {
		t.Helper()
		rec := send(http.MethodGet, path, "", actingRequestAdmin)
		var got AdminTVGuideSuggestionList
		decodeBody(t, rec.Body, &got)
		if rec.Code != http.StatusOK || got.Items == nil || got.Partial {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
		out := []string{}
		for _, s := range got.Items {
			out = append(out, s.ChannelKey+":"+s.Reason)
		}
		return out
	}
	if got := keys("/channels/ch-2/guide-suggestions"); !slices.Equal(got, []string{"three.example:guide_id", "two.example:similar"}) {
		t.Errorf("suggestions for Two HD = %v", got)
	}
	if got := keys("/channels/ch-2/guide-suggestions?limit=1"); !slices.Equal(got, []string{"three.example:guide_id"}) {
		t.Errorf("one suggestion for Two HD = %v", got)
	}
	if got := keys("/channels/ch-1/guide-suggestions"); len(got) != 0 {
		t.Errorf("suggestions for Comedy = %v, want none", got)
	}
	requireProblem(t, send(http.MethodGet, "/channels/ch-404/guide-suggestions", "", actingRequestAdmin), TypeNotFound)
	// A scheduled channel has no guide: not found, as the server's live
	// channel read finds none.
	requireProblem(t, send(http.MethodGet, "/channels/ch-scheduled/guide-suggestions", "", actingRequestAdmin), TypeNotFound)
	for _, c := range admin.Guide.Channels {
		if c.Current.Match != "" && c.Current.Match != livetv.GuideMatchNone {
			t.Errorf("asking for suggestions mapped %s: %+v", c.ID, c.Current)
		}
	}
}

// tvLiveFixtureCases are the fixtures of the live channel routes. They are a
// group of their own, listed after every other, so adding to them renumbers
// no earlier fixture's request.
func tvLiveFixtureCases(viewer map[string]string) []fixtureCase {
	schema := "#/components/schemas/"
	star := with(actingRequestAdmin, "If-Match", "*")
	live := func(sourceLimit int) func(*testing.T, *Dependencies) {
		return func(_ *testing.T, deps *Dependencies) {
			settings := tv.DefaultSettings()
			settings.Enabled, settings.LiveEnabled = true, true
			deps.TV, deps.TVLive = fakeTV{settings: settings, liveReady: true}, newFakeTVLive(sourceLimit, "ch-a", "ch-b")
			deps.Now = func() time.Time { return fakeTVTime }
		}
	}
	admin := func(_ *testing.T, deps *Dependencies) {
		fake := livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist, Channels: []livetv.LineupChannel{
			{Key: "num:1", KeyMethod: livetv.KeyNumber, Name: "One", Number: "1", GuideID: "one.example"},
		}, Tuners: []livetv.DiscoveredTuner{{DeviceID: "10AB20CD", Model: "Tuner", TunerCount: 2}}})
		fake.Guide.Channels = []livetv.MappableChannel{{ID: "ch-1", Name: "Comedy"}}
		fake.SetClock(func() time.Time { return fakeTVTime })
		deps.AdminTV, deps.AdminTVSources, deps.AdminTVGuide, deps.AdminTVStreams, deps.AdminTVJobs = newFakeAdminTV(), fake, fake, fake, fake.Jobs
	}
	c := func(name, operationID, method, path, body string, headers map[string]string, status int, bodySchema, scenario string, deps func(*testing.T, *Dependencies)) fixtureCase {
		out := fixtureCase{name: name, operationID: operationID, method: method, path: Prefix + path, headers: headers, body: body,
			status: status, scenario: scenario, deps: deps, assertHeaders: []string{"Content-Type"}, schema: schema + bodySchema}
		switch {
		case status == http.StatusNoContent:
			out.schema, out.assertHeaders = "", []string{"Cache-Control"}
		case status >= 400:
			out.schema = schema + "Problem"
		}
		return out
	}
	absent := func(_ *testing.T, deps *Dependencies) {
		settings := tv.DefaultSettings()
		settings.Enabled = true
		deps.TV = fakeTV{settings: settings}
	}
	// withChannels is admin with one playlist source (source-1) of three
	// channels in two groups, all turned off, as a refresh leaves them.
	withChannels := func(t *testing.T, deps *Dependencies) {
		admin(t, deps)
		fake := deps.AdminTVSources.(*livetvfake.Admin)
		ctx := t.Context()
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels/antenna.txt"}}}
		src, err := fake.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new("Antenna"), Config: &config})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fake.ApplyLineup(ctx, src.ID, src.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
			{Key: "loc:0a1b", KeyMethod: livetv.KeyLocator, Name: "News One", Number: "101", Group: "News", GuideID: "news1.example"},
			{Key: "loc:0a1c", KeyMethod: livetv.KeyLocator, Name: "News Two", Number: "102", Group: "News", GuideID: "news2.example"},
			{Key: "loc:0a1d", KeyMethod: livetv.KeyLocator, Name: "Match Day", Group: "Sports"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	return []fixtureCase{
		c("tv_live_session_started", "startTVLiveSession", http.MethodPost, "/tv/channels/ch-a/session", liveStartBody("attempt-1", ""), viewer, http.StatusCreated, "TVLiveSession",
			"A session on a live channel: its state, the master playlist to play, how far back the profile may seek, and the program on air.", live(0)),
		c("tv_live_session_not_available", "startTVLiveSession", http.MethodPost, "/tv/channels/ch-a/session", liveStartBody("attempt-1", ""), viewer, http.StatusNotImplemented, "",
			"A server without live channels: every live operation answers 501, whatever the request.", absent),
		c("tv_live_session_channel_not_found", "startTVLiveSession", http.MethodPost, "/tv/channels/ch-zzz/session", liveStartBody("attempt-1", ""), viewer, http.StatusNotFound, "",
			"A channel that is not live, does not exist, or that the profile may not watch now: one not-found answer for all three.", live(0)),
		c("tv_live_session_heartbeat_unknown", "heartbeatTVLiveSession", http.MethodPost, "/tv/sessions/session-404/heartbeat", `{"is_paused":false}`, viewer, http.StatusNotFound, "",
			"A heartbeat for a session that is not the acting profile's, or that expired.", live(0)),
		c("tv_live_session_stopped", "stopTVLiveSession", http.MethodDelete, "/tv/sessions/session-404", "", viewer, http.StatusNoContent, "",
			"Stopping a session, here one already gone: 204 either way.", live(0)),
		c("admin_tv_source_created", "createAdminTVSource", http.MethodPost, "/admin/tv/sources",
			`{"kind":"playlist","name":"Antenna","playlist":{"file":"channels/antenna.txt"},"stream_limit":2}`, actingRequestAdmin, http.StatusCreated, "AdminTVSource",
			"A playlist source read from the server's TV import directory: created turned off, with its address stored and never returned.", admin),
		c("admin_tv_source_test_draft", "testAdminTVSourceDraft", http.MethodPost, "/admin/tv/sources/test",
			`{"kind":"playlist","playlist":{"file":"channels/antenna.txt"}}`, actingRequestAdmin, http.StatusOK, "AdminTVSourceTestResult",
			"A source address tested before it is stored: how many channels it lists.", admin),
		c("admin_tv_tuners_discovered", "discoverAdminTVTuners", http.MethodPost, "/admin/tv/sources/tuner/discover", "", actingRequestAdmin, http.StatusOK, "CollectionAdminTVDiscoveredTuner",
			"A tuner found on the server's network, by device id and tuner count; no address.", admin),
		c("admin_tv_sources_list", "listAdminTVSources", http.MethodGet, "/admin/tv/sources", "", actingRequestAdmin, http.StatusOK, "CollectionAdminTVSource",
			"The live sources, here none yet.", admin),
		c("admin_tv_source_channels_page", "listAdminTVSourceChannels", http.MethodGet, "/admin/tv/sources/source-1/channels?group=News&limit=1", "",
			actingRequestAdmin, http.StatusOK, "AdminTVSourceChannelList",
			"The first page of one group's channels. A source has no bound on its channels, so the list is paged: follow page.next_cursor, sent with the same filters, until page.has_more is false.", withChannels),
		c("admin_tv_source_groups", "listAdminTVSourceGroups", http.MethodGet, "/admin/tv/sources/source-1/groups", "", actingRequestAdmin, http.StatusOK,
			"CollectionAdminTVSourceGroup", "A source's groups with how many channels each has, how many the last refresh listed and how many are on.", withChannels),
		c("admin_tv_source_groups_lookup", "lookupAdminTVSourceGroups", http.MethodPost, "/admin/tv/sources/source-1/groups/lookup",
			`{"groups":["News","Unknown"]}`, actingRequestAdmin, http.StatusOK, "AdminTVSourceGroupLookupResult",
			"The counts for selected groups. Only News is in this lineup.", withChannels),
		c("admin_tv_source_removal_due", "getAdminTVSourceRemovalDue", http.MethodGet, "/admin/tv/sources/source-1/removal-due?remove_unlisted_after_days=0", "",
			actingRequestAdmin, http.StatusOK, "AdminTVSourceRemovalDue",
			"What a window of 0 days would make due, asked before saving it: here no channel the source no longer lists.", withChannels),
		c("admin_tv_source_channels_switched", "switchAdminTVSourceChannels", http.MethodPost, "/admin/tv/sources/source-1/channels/switch",
			`{"enabled":true,"groups":["News"]}`, actingRequestAdmin, http.StatusOK, "AdminTVSourceChannelSwitchResult",
			"The channels of one group turned on in one write.", withChannels),
		c("admin_tv_source_channels_switched_by_filter", "switchAdminTVSourceChannels", http.MethodPost, "/admin/tv/sources/source-1/channels/switch",
			`{"enabled":true,"filter":{"group":"News","match":"none"},"expected_matched":2}`, actingRequestAdmin, http.StatusOK, "AdminTVSourceChannelSwitchResult",
			"The channels a filter of the list keeps turned on in one write: the two the list was shown to match.", withChannels),
		c("admin_tv_source_channels_switch_stale", "switchAdminTVSourceChannels", http.MethodPost, "/admin/tv/sources/source-1/channels/switch",
			`{"enabled":false,"filter":{"present":true},"expected_matched":999}`, actingRequestAdmin, http.StatusConflict, "",
			"The filter keeps another number of channels than the list showed: nothing was switched. Read the list again.", withChannels),
		c("admin_tv_source_not_found", "refreshAdminTVSource", http.MethodPost, "/admin/tv/sources/source-404/refresh", "", actingRequestAdmin, http.StatusNotFound, "",
			"A refresh of a source that does not exist.", admin),
		c("admin_tv_guide_source_created", "createAdminTVGuideSource", http.MethodPost, "/admin/tv/guide-sources",
			`{"name":"Guide","file":"guide/guide.xml","refresh_interval_seconds":21600}`, actingRequestAdmin, http.StatusCreated, "AdminTVGuideSource",
			"A guide source read from the server's TV import directory, created turned off.", admin),
		c("admin_tv_channel_guide_off", "putAdminTVChannelGuide", http.MethodPut, "/admin/tv/channels/ch-1/guide", `{"match":"off"}`, star, http.StatusOK, "AdminTVSourceChannel",
			"A channel told it has no guide: its time shows no listings.", admin),
		c("admin_tv_job_not_found", "getAdminTVJob", http.MethodGet, "/admin/tv/jobs/job-404", "", actingRequestAdmin, http.StatusNotFound, "",
			"A job that does not exist, or finished more than an hour ago.", admin),
		c("admin_tv_guide_source_address_incomplete", "updateAdminTVGuideSource", http.MethodPatch, "/admin/tv/guide-sources/guide-404", `{"headers":{"X-Key":"value"}}`, star, http.StatusUnprocessableEntity, "",
			"Headers sent without an address: they belong to the address, which an edit replaces whole or leaves alone.", admin),
		c("admin_tv_streams", "listAdminTVStreams", http.MethodGet, "/admin/tv/streams", "", actingRequestAdmin, http.StatusOK, "AdminTVStreams",
			"What the server is ingesting and who is watching, here nothing.", admin),
		c("admin_tv_guide_suggestions", "listAdminTVGuideSuggestions", http.MethodGet, "/admin/tv/channels/ch-1/guide-suggestions?limit=3", "", actingRequestAdmin,
			http.StatusOK, "AdminTVGuideSuggestionList",
			"The guide channels offered to a live channel named Comedy whose guide id names none: one with its very name, then one whose name is it but for a quality tag; a guide channel named Harbor News is not offered. Picking one is putAdminTVChannelGuide with match override.",
			func(t *testing.T, deps *Dependencies) {
				admin(t, deps)
				fake := deps.AdminTVGuide.(*livetvfake.Admin)
				ctx, enabled := t.Context(), true
				name := "Guide"
				source, err := fake.Guide.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &enabled})
				if err != nil {
					t.Fatal(err)
				}
				listed := []livetv.GuideChannel{{Key: "comedy.example", DisplayNames: []string{"Comedy"}},
					{Key: "comedy-hd.example", DisplayNames: []string{"Comedy HD"}}, {Key: "news.example", DisplayNames: []string{"Harbor News"}}}
				if err := fake.Guide.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, listed); err != nil {
					t.Fatal(err)
				}
				if err := fake.Guide.RecordGuideRefresh(ctx, source.ID, livetv.SourceOK, "", livetv.GuideStats{Channels: len(listed)}); err != nil {
					t.Fatal(err)
				}
			}),
	}
}

// TestTVLiveDeliveryRoutes pins the three delivery paths: registered whatever
// is in the build, answering 501 until a delivery handler exists, and then
// handing the request to it untouched, with no account credential asked
// for: the grant in the path is the authorization.
func TestTVLiveDeliveryRoutes(t *testing.T) {
	live := newFakeTVLive(0, "ch-a")
	var delivery http.Handler
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled, settings.LiveEnabled = true, true
	deps.TV, deps.TVLive = fakeTV{settings: settings, liveReady: true}, live
	deps.TVLiveDelivery = func() http.Handler { return delivery }
	deps.Now = func() time.Time { return fakeTVTime }
	h := newTestHandler(t, deps)

	rec := do(t, h, http.MethodPost, Prefix+"/tv/channels/ch-a/session", liveStartBody("try-1", ""), tvTestViewer)
	var session TVLiveSession
	decodeBody(t, rec.Body, &session)
	if rec.Code != http.StatusCreated || !strings.HasPrefix(session.MasterURL, livetv.DeliveryPrefix) {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	base := strings.TrimSuffix(session.MasterURL, livetv.MasterName)
	paths := []string{session.MasterURL, base + livetv.MediaPath(1), base + "e/1/seg_000001.ts"}
	for _, path := range paths {
		rec := do(t, h, http.MethodGet, path, "", nil)
		if rec.Code != http.StatusNotImplemented {
			t.Errorf("%s without a delivery handler = %d %s, want 501", livetv.ScrubDeliveryPath(path), rec.Code, rec.Body.String())
		}
	}

	delivery = &livetvfake.Delivery{Grants: livetvfake.Grants{}, Guard: live.Sessions, Hub: live.Hub}
	rec = do(t, h, http.MethodGet, session.MasterURL, "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != livetv.ContentTypeHLS || rec.Header().Get("Cache-Control") != livetv.DeliveryCache ||
		rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("master playlist = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, livetv.DeliveryPrefix+"not-a-grant/"+livetv.MasterName, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown grant = %d, want 404", rec.Code)
	}
	if rec := do(t, h, http.MethodPost, session.MasterURL, "", nil); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Errorf("a POST to a delivery path = %d", rec.Code)
	}

	// HEAD answers each path's headers with no body.
	for _, path := range []string{session.MasterURL, base + livetv.MediaPath(1), base + "e/1/seg_000008.ts"} {
		rec := do(t, h, http.MethodHead, path, "", nil)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != livetv.DeliveryCache || rec.Header().Get("Content-Type") == "" {
			t.Errorf("HEAD %s = %d with %d bytes, %v", livetv.ScrubDeliveryPath(path), rec.Code, rec.Body.Len(), rec.Header())
		}
	}
	if !strings.Contains(livetv.DeliveryCache, "no-store") || !strings.Contains(livetv.DeliveryCache, "no-transform") || !strings.Contains(livetv.DeliveryCache, "private") {
		t.Errorf("delivery answers are cached as %q", livetv.DeliveryCache)
	}

	// A refusal the handler names has its problem document, the handler's
	// own headers, and no trace of the header that named it.
	refused := func(path string, want ProblemType) {
		t.Helper()
		rec := do(t, h, http.MethodGet, path, "", nil)
		var doc struct {
			Type   string `json:"type"`
			Status int    `json:"status"`
		}
		decodeBody(t, rec.Body, &doc)
		// A delivery answer keeps the delivery paths' caching header, also
		// when it is a problem.
		if rec.Code != want.Status || doc.Status != want.Status || doc.Type != want.URI() || rec.Header().Get("Content-Type") != "application/problem+json" ||
			rec.Header().Get(livetv.DeliveryRefusalHeader) != "" || rec.Header().Get("Cache-Control") != livetv.DeliveryCache {
			t.Errorf("want problem %s: got %d %+v, headers %v", want.URI(), rec.Code, doc, rec.Header())
		}
	}
	refused(livetv.DeliveryPrefix+"not-a-grant/"+livetv.MasterName, TypeNotFound)
	held, err := live.Store.Get(t.Context(), string(session.ID))
	if err != nil {
		t.Fatal(err)
	}
	rendition, _ := live.Hub.Rendition(held.IngestID)
	rendition.(*livetvfake.Rendition).Restart()
	refused(base+livetv.MediaPath(1), TypeTVEpochRetired)
	refused(base+"e/1/seg_000008.ts", TypeTVEpochRetired)
	_, _ = live.EndFor(t.Context(), livetv.SessionFilter{}, livetv.EndStopped)
	refused(session.MasterURL, TypeTVSessionEnded)
}

// A grant the installation did not issue, and a session that has spent its
// budget of requests, are answered by the server they reach: neither is sent
// to the server that holds the channel, nor served.
func TestTVLiveDeliveryIsCheckedBeforeItIsForwarded(t *testing.T) {
	var wait time.Duration
	var grantErr error
	passed := 0
	deps := fixtureDeps()
	deps.TVLiveDelivery = func() http.Handler { return http.NotFoundHandler() }
	deps.TVLiveFetch = func(*http.Request) (string, time.Duration, error) { return "", wait, grantErr }
	deps.ForwardTVLive = func(w http.ResponseWriter, _ *http.Request) (bool, error) {
		passed++
		w.WriteHeader(http.StatusOK)
		return true, nil
	}
	h := newTestHandler(t, deps)
	fetch := func() *httptest.ResponseRecorder {
		return do(t, h, http.MethodGet, livetv.DeliveryPrefix+"some-grant/"+livetv.MasterName, "", nil)
	}
	if rec := fetch(); rec.Code != http.StatusOK || passed != 1 {
		t.Fatalf("a good fetch = %d, forwarded %d times", rec.Code, passed)
	}
	wait = 1500 * time.Millisecond
	if rec := fetch(); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" || rec.Header().Get("Cache-Control") != livetv.DeliveryCache {
		t.Errorf("a session over its budget is answered %d with %v", rec.Code, rec.Header())
	}
	wait, grantErr = 0, livetv.ErrNotFound
	if rec := fetch(); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), TypeNotFound.URI()) {
		t.Errorf("an unknown grant is answered %d %s", rec.Code, rec.Body)
	}
	if passed != 1 {
		t.Errorf("a refused fetch was forwarded")
	}
}

// TestTVLiveDeliveryRefusalsHaveAProblem pins the problem each refusal a
// delivery handler can name is answered with, and that a name the route
// does not know gets none and goes out as the handler wrote it.
func TestTVLiveDeliveryRefusalsHaveAProblem(t *testing.T) {
	if p := tvLiveDeliveryProblem("something else"); p != nil {
		t.Errorf("an unknown refusal was given a problem: %v", p)
	}
	for refusal, status := range map[string]int{livetv.RefusalStarting: 503, livetv.RefusalCheckUnavailable: 503, livetv.RefusalBusy: 503, livetv.RefusalSessionEnded: 410, livetv.RefusalEpochRetired: 410, livetv.RefusalNotFound: 404} {
		if p := tvLiveDeliveryProblem(refusal); p == nil || p.Status != status {
			t.Errorf("refusal %s is answered %v, want %d", refusal, p, status)
		}
	}
}

// TestAdminTVSourceLimitsAnswerConflict pins the status the operations
// document for one source too many: 409, for sources and guide sources
// alike, and for a second source of one tuner device.
func TestAdminTVSourceLimitsAnswerConflict(t *testing.T) {
	h, _ := adminTVLiveHandler(t)
	create := func(path, body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+path, body, actingRequestAdmin)
	}
	for i := range livetv.MaxSources {
		if rec := create("/sources", fmt.Sprintf(`{"kind":"playlist","name":"Source %d","playlist":{"file":"lists/%d.txt"}}`, i, i)); rec.Code != http.StatusCreated {
			t.Fatalf("source %d = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	requireProblem(t, create("/sources", `{"kind":"playlist","name":"One more","playlist":{"file":"lists/more.txt"}}`), TypeConflict)
	for i := range livetv.MaxGuideSources {
		if rec := create("/guide-sources", fmt.Sprintf(`{"name":"Guide %d","file":"guide/%d.xml"}`, i, i)); rec.Code != http.StatusCreated {
			t.Fatalf("guide source %d = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	requireProblem(t, create("/guide-sources", `{"name":"One more","file":"guide/more.xml"}`), TypeConflict)
}

// deviceTaken is a source service on which another source already has the
// tuner an edit names.
type deviceTaken struct{ livetv.SourceAdmin }

func (deviceTaken) UpdateSource(context.Context, string, int64, livetv.SourceEdit) (livetv.Source, error) {
	return livetv.Source{}, livetv.ErrDeviceInUse
}

// TestAdminTVSourceEditToATakenTunerAnswersConflict: a source edited to the
// tuner another source has answers 409, as creating one does.
func TestAdminTVSourceEditToATakenTunerAnswersConflict(t *testing.T) {
	admin := livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindTuner})
	source, err := admin.CreateSource(t.Context(), tv.SourceKindTuner, livetv.SourceEdit{Name: new("Rooftop"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{DeviceID: "10AB20CD"}}})
	if err != nil {
		t.Fatal(err)
	}
	deps := fixtureDeps()
	deps.AdminTVSources = deviceTaken{admin}
	rec := do(t, newTestHandler(t, deps), http.MethodPatch, adminTV+"/sources/"+source.ID, `{"tuner":{"device_id":"99EF00AA"}}`, with(actingRequestAdmin, "If-Match", "*"))
	requireProblem(t, rec, TypeConflict)
}

// TestRenditionErrorsAnswerRetryLater pins what a start answers when the
// channel's rendition could not run: 503 with Retry-After for a packager
// that failed, scratch space that is full and a stream that changed while
// starting, and never a 500.
func TestRenditionErrorsAnswerRetryLater(t *testing.T) {
	for _, err := range []error{livetv.ErrPackagerFailed, livetv.ErrScratchFull, livetv.ErrStreamChanged, livetv.ErrServerStopping} {
		p := liveProblem(fmt.Errorf("start: %w", err), "TV channel")
		if p.Status != http.StatusServiceUnavailable || p.headers.Get("Retry-After") == "" {
			t.Errorf("%v answers %d with Retry-After %q; want 503 and a retry", err, p.Status, p.headers.Get("Retry-After"))
		}
	}
}

// TestABlockedSourceIsAFinalRefusal pins what a start answers when the
// address rule refuses the channel's stream address: 422 tv_source_refused,
// once and for a repeat of the attempt alike, with no Retry-After to send a
// player around again, and with nothing of the address in the answer. A
// source that could not be reached stays a 503 to retry.
func TestABlockedSourceIsAFinalRefusal(t *testing.T) {
	const host = "internal-streams.example.test"
	live := newFakeTVLive(0, "ch-a")
	live.Hub.JoinErr = fmt.Errorf("dial tcp %s:8080 (10.1.2.3): %w", host, livetv.ErrBlockedAddress)
	h := tvLiveHandler(t, live)
	for range 2 { // the second is the attempt's repeat, answered from its record
		rec := do(t, h, http.MethodPost, Prefix+"/tv/channels/ch-a/session", liveStartBody("try-1", ""), tvTestViewer)
		requireProblem(t, rec, TypeTVSourceRefused)
		if rec.Header().Get("Retry-After") != "" {
			t.Errorf("a final refusal carries Retry-After %q", rec.Header().Get("Retry-After"))
		}
		for _, leak := range []string{host, "10.1.2.3", "8080", "dial tcp"} {
			if strings.Contains(rec.Body.String(), leak) {
				t.Errorf("the answer holds %q: %s", leak, rec.Body.String())
			}
		}
	}
	if TypeTVSourceRefused.Status != http.StatusUnprocessableEntity || TypeTVSourceRefused.ID != "tv_source_refused" {
		t.Errorf("the problem is %+v", TypeTVSourceRefused)
	}
	live.Hub.JoinErr = fmt.Errorf("status 403: %w", livetv.ErrUpstreamDenied)
	rec := do(t, h, http.MethodPost, Prefix+"/tv/channels/ch-a/session", liveStartBody("try-2", ""), tvTestViewer)
	requireProblem(t, rec, TypeDependencyUnavailable)
	if rec.Header().Get("Retry-After") == "" {
		t.Error("a source that said no lost its Retry-After")
	}
}

// retryingError is a source paused for a while, as the feeder answers a
// start during a slow-down: it says how long.
type retryingError struct {
	err  error
	wait time.Duration
}

func (e retryingError) Error() string             { return e.err.Error() }
func (e retryingError) Unwrap() error             { return e.err }
func (e retryingError) RetryAfter() time.Duration { return e.wait }

// TestAPausedSourceSaysHowLong pins what a start answers while its source
// asked to be left alone, or its channel rests after it failed: 503 with the
// wait's own Retry-After, a second at least and the longest rest at most, not
// the five seconds of a source that could not be reached.
func TestAPausedSourceSaysHowLong(t *testing.T) {
	for wait, want := range map[time.Duration]string{
		40 * time.Second: "40", 1500 * time.Millisecond: "2", 9 * time.Minute: "540", time.Hour: "600", 0: "1",
	} {
		for _, err := range []error{livetv.ErrUpstreamUnavailable, livetv.ErrUpstreamDenied} {
			p := liveProblem(fmt.Errorf("start: %w", retryingError{err: err, wait: wait}), "TV channel")
			if p.Status != http.StatusServiceUnavailable || p.headers.Get("Retry-After") != want {
				t.Errorf("%v paused %v: %d with Retry-After %q, want 503 and %s", err, wait, p.Status, p.headers.Get("Retry-After"), want)
			}
		}
	}
}

// A refresh with force asks the service for a forced one, which applies what
// it reads past the shrink gate; one without asks for an ordinary refresh.
func TestAdminTVRefreshForceIsAskedForOnlyWhenSent(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	var source AdminTVSource
	rec := do(t, h, http.MethodPost, adminTV+"/sources", `{"kind":"playlist","name":"Antenna","playlist":{"url":"`+liveTestAddress+`"}}`, actingRequestAdmin)
	decodeBody(t, rec.Body, &source)
	var guide AdminTVGuideSource
	rec = do(t, h, http.MethodPost, adminTV+"/guide-sources", `{"name":"Guide","url":"`+liveTestAddress+`/guide.xml"}`, actingRequestAdmin)
	decodeBody(t, rec.Body, &guide)
	if source.ID == "" || guide.ID == "" {
		t.Fatalf("created %+v and %+v", source, guide)
	}
	for _, path := range []string{"/sources/" + string(source.ID) + "/refresh", "/guide-sources/" + string(guide.ID) + "/refresh"} {
		var job AdminTVJob
		rec := do(t, h, http.MethodPost, adminTV+path, "", actingRequestAdmin)
		decodeBody(t, rec.Body, &job)
		finishedTVJob(t, h, job.ID)
		rec = do(t, h, http.MethodPost, adminTV+path+"?force=true", "", actingRequestAdmin)
		decodeBody(t, rec.Body, &job)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("forced refresh = %d %s", rec.Code, rec.Body.String())
		}
		finishedTVJob(t, h, job.ID)
	}
	if want := []string{string(source.ID), string(guide.ID)}; fmt.Sprint(admin.Forced) != fmt.Sprint(want) {
		t.Errorf("forced refreshes asked for %v; want %v", admin.Forced, want)
	}
}

// A refresh past the shrink gate needs what an edit of the source needs: a
// key scoped to refreshes may refresh, and is refused force.
func TestAdminTVRefreshForceNeedsAnUnscopedCaller(t *testing.T) {
	admin := livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist, Channels: []livetv.LineupChannel{
		{Key: "num:1", KeyMethod: livetv.KeyNumber, Name: "One", Number: "1", Locator: livetv.NewSecret(liveTestAddress + "/1.ts")},
	}})
	deps := fixtureDeps()
	deps.AdminTV, deps.AdminTVSources, deps.AdminTVGuide, deps.AdminTVStreams, deps.AdminTVJobs = newFakeAdminTV(), admin, admin, admin, admin.Jobs
	deps.Auth = apimw.NewAuthMiddleware(fakeTokens{}, fakeSessions{}, fakeAPIKeys{keys: map[string]*models.APIKey{
		"sa_refresh": {ID: 1, UserID: 2, Scopes: []string{auth.ScopeAdminTVRefresh}},
		"sa_admin":   {ID: 2, UserID: 2},
	}}, fakeUsers{users: map[int]*models.User{2: {ID: 2, Role: "admin", Enabled: true}}})
	h := newTestHandler(t, deps)
	var source AdminTVSource
	decodeBody(t, do(t, h, http.MethodPost, adminTV+"/sources", `{"kind":"playlist","name":"Antenna","playlist":{"url":"`+liveTestAddress+`"}}`,
		bearer("sa_admin")).Body, &source)
	var guide AdminTVGuideSource
	decodeBody(t, do(t, h, http.MethodPost, adminTV+"/guide-sources", `{"name":"Guide","url":"`+liveTestAddress+`/guide.xml"}`,
		bearer("sa_admin")).Body, &guide)
	if source.ID == "" || guide.ID == "" {
		t.Fatalf("created %+v and %+v", source, guide)
	}
	for _, path := range []string{"/sources/" + string(source.ID) + "/refresh", "/guide-sources/" + string(guide.ID) + "/refresh"} {
		rec := do(t, h, http.MethodPost, adminTV+path, "", bearer("sa_refresh"))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s by a refresh key = %d %s", path, rec.Code, rec.Body.String())
		}
		var job AdminTVJob
		decodeBody(t, rec.Body, &job)
		finishedTVJobAs(t, h, job.ID, bearer("sa_admin"))
		requireProblem(t, do(t, h, http.MethodPost, adminTV+path+"?force=true", "", bearer("sa_refresh")), TypePermissionDenied)
		rec = do(t, h, http.MethodPost, adminTV+path+"?force=true", "", bearer("sa_admin"))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s forced by an unscoped key = %d %s", path, rec.Code, rec.Body.String())
		}
		decodeBody(t, rec.Body, &job)
		finishedTVJobAs(t, h, job.ID, bearer("sa_admin"))
	}
	if want := []string{string(source.ID), string(guide.ID)}; fmt.Sprint(admin.Forced) != fmt.Sprint(want) {
		t.Errorf("forced refreshes %v; want only the unscoped key's %v", admin.Forced, want)
	}
}

// A held job says what it held in its kind's terms: a guide's programs, 0
// included, and a source's absent and new channels, never the other's.
func TestAdminTVHeldJobSaysWhatItsKindHeld(t *testing.T) {
	since := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	guide, err := json.Marshal(adminTVJobOf(livetv.Job{Kind: livetv.JobGuideRefresh, State: livetv.JobSucceeded, CreatedAt: since,
		Held: &livetv.HeldError{Code: livetv.HeldShrank, From: 30, To: 30, FromPrograms: 1200, ToPrograms: 0, Since: since}}))
	if err != nil {
		t.Fatal(err)
	}
	source, err := json.Marshal(adminTVJobOf(livetv.Job{Kind: livetv.JobSourceRefresh, State: livetv.JobSucceeded, CreatedAt: since,
		Held: &livetv.HeldError{Code: livetv.HeldRekeyed, From: 200, To: 250, Absent: 200, New: 250, Since: since}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body       []byte
		has, hasNo []string
	}{
		{guide, []string{`"to_programs":0`, `"from_programs":1200`, `"code":"shrank"`}, []string{`"absent"`, `"new"`}},
		{source, []string{`"absent":200`, `"new":250`, `"code":"rekeyed"`, `"forced":false`}, []string{`programs`}},
	} {
		for _, want := range c.has {
			if !strings.Contains(string(c.body), want) {
				t.Errorf("%s lacks %s", c.body, want)
			}
		}
		for _, unwanted := range c.hasNo {
			if strings.Contains(string(c.body), unwanted) {
				t.Errorf("%s has %s", c.body, unwanted)
			}
		}
	}
}

// oneTVLive reads as one session, whatever its id.
type oneTVLive struct {
	TVLiveService
	session livetv.Session
}

func (f oneTVLive) TVLiveSession(context.Context, access.Scope, string, time.Duration) (livetv.Session, error) {
	return f.session, nil
}

// someHomeRows answers rows as a profile's On Now rows.
type someHomeRows struct {
	TVHomeRowsService
	rows []handlers.TVHomeRowView
}

func (f someHomeRows) ProfileHomeRows(context.Context, int, string, bool) ([]handlers.TVHomeRowView, string, error) {
	return f.rows, "r1", nil
}

// tvClientReadFixtureCases are the live session and home rows reads the
// native clients decode. They come last, so they renumber no other case.
func tvClientReadFixtureCases(viewer map[string]string) []fixtureCase {
	enabled := func(deps *Dependencies) {
		settings := tv.DefaultSettings()
		settings.Enabled, settings.LiveEnabled = true, true
		deps.TV = fakeTV{settings: settings, liveReady: true}
		deps.Now = func() time.Time { return fakeTVTime }
	}
	session := func(name, scenario string, s livetv.Session) fixtureCase {
		s.ID, s.ChannelID, s.CreatedAt, s.ExpiresAt = "session-7", "ch-104", fakeTVTime, fakeTVTime.Add(45*time.Second)
		return fixtureCase{name: name, operationID: "getTVLiveSession", scenario: scenario, method: http.MethodGet, path: Prefix + "/tv/sessions/session-7",
			headers: viewer, status: http.StatusOK, assertHeaders: []string{"Content-Type"}, schema: "#/components/schemas/TVLiveSession",
			deps: func(_ *testing.T, deps *Dependencies) {
				enabled(deps)
				deps.TVLive = oneTVLive{session: s}
			}}
	}
	return []fixtureCase{
		session("tv_live_session_ready", "A session that is ready on a source that sends unevenly: the master playlist to load, how far back the viewer can rewind now, where a player that sets its own start begins, and what the server does with the stream.",
			livetv.Session{State: livetv.SessionReady, MasterPath: livetv.MasterPath("grant-session-7"),
				Timeshift: 30 * time.Minute, WindowStart: fakeTVTime.Add(-10 * time.Minute), StartOffset: 12 * time.Second,
				Inventory: livetv.Inventory{Captions: []string{"CC1"}},
				Playback: &livetv.PlaybackReport{At: fakeTVTime, Decision: livetv.Decision{
					Source:  livetv.StreamInfo{Input: "ts", VideoCodec: "mpeg2video", Width: 1920, Height: 1080, FrameRate: 29.97, Interlaced: true, AudioCodec: "ac3", AudioChannels: 6},
					Plan:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, FrameRate: 29.97, Deinterlace: true, AudioCodec: "aac", AudioChannels: 2},
					Reasons: []livetv.PlanReason{{Code: "video_codec_not_h264", Value: "mpeg2video"}, {Code: "interlaced"}, {Code: "audio_codec", Value: "ac3"}}},
					Stats: livetv.RenditionStats{Epochs: 1, Speed: 1, OutputBitrate: 8_000_000}}}),
		session("tv_live_session_direct", "A session that is ready and was given the channel as its source sends it: the stream to play, no master playlist, and nothing changed about the stream.",
			livetv.Session{State: livetv.SessionReady, Direct: true, MasterPath: livetv.MasterPath("grant-session-7"), Timeshift: 30 * time.Minute,
				Playback: &livetv.PlaybackReport{At: fakeTVTime, Decision: livetv.Decision{
					Source: livetv.StreamInfo{Input: "ts", VideoCodec: "mpeg2video", Width: 1920, Height: 1080, FrameRate: 29.97, Interlaced: true, AudioCodec: "ac3", AudioChannels: 6},
					Plan:   livetv.RenditionPlan{VideoCopy: true, AudioCopy: true, VideoCodec: "mpeg2video", Width: 1920, Height: 1080, FrameRate: 29.97, AudioCodec: "ac3", AudioChannels: 6}}}}),
		session("tv_live_session_replaced", "A session that ended because the same player started another channel: no master playlist, and end_reason says why.",
			livetv.Session{State: livetv.SessionEnded, EndReason: livetv.EndReplaced, EndedAt: fakeTVTime}),
		{name: "tv_home_rows_list", operationID: "listTVHomeRows", method: http.MethodGet, path: Prefix + "/tv/home-rows", headers: viewer,
			scenario: "The On Now rows of a profile's Home in display order: the administrator's row of a group at the top, then the profile's own row of its favorites after a Home section.",
			status:   http.StatusOK, assertHeaders: []string{"Content-Type", "ETag"}, schema: "#/components/schemas/TVHomeRowList",
			deps: func(_ *testing.T, deps *Dependencies) {
				enabled(deps)
				deps.TVHomeRows = someHomeRows{rows: []handlers.TVHomeRowView{
					{ID: "row-1", Title: "News now", Source: tv.HomeRowSource{Source: "group", Group: "News"}, ItemLimit: 20, Available: true},
					{ID: "row-2", Source: tv.HomeRowSource{Source: "favorites"}, ItemLimit: 12, After: new("section-continue"), Own: true, Available: true},
				}}
			}},
	}
}

// The bytes of a direct session's stream are counted as playback, on a route of its
// own, and those of its headers are not.
func TestADirectStreamIsCountedForItsViewer(t *testing.T) {
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled, settings.LiveEnabled = true, true
	deps.TV, deps.TVLive = fakeTV{settings: settings, liveReady: true}, &fakeTVLive{}
	deps.TVLiveDelivery = func() http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	}
	deps.TVLiveFetch = func(*http.Request) (string, time.Duration, error) { return "s1", 0, nil }
	var counted []string
	counts := func(as string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				counted = append(counted, as)
				next.ServeHTTP(w, r)
			})
		}
	}
	deps.ObserveTVLiveSegment, deps.ObserveTVLiveStream = counts("segment"), counts("stream")
	h := newTestHandler(t, deps)
	base := livetv.DeliveryPrefix + "grant/"
	do(t, h, http.MethodGet, base+livetv.StreamName, "", nil)
	do(t, h, http.MethodHead, base+livetv.StreamName, "", nil)
	do(t, h, http.MethodGet, base+livetv.MasterName, "", nil)
	do(t, h, http.MethodGet, base+"e/1/seg_000001.ts", "", nil)
	if !slices.Equal(counted, []string{"stream", "segment"}) {
		t.Errorf("counted %v", counted)
	}
}
