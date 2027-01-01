package delivery_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/livetv/session"
)

const installation = "install-1"

type clock struct{ at atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.at.Store(time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC).UnixNano())
	return c
}
func (c *clock) Now() time.Time          { return time.Unix(0, c.at.Load()).UTC() }
func (c *clock) Advance(d time.Duration) { c.at.Add(int64(d)) }

// allowed is Access with a switch: refused answers not found, err answers
// a failed read, and revision is the profile's access revision. It records
// whether it was ever asked with a context that had ended.
type allowed struct {
	mu       sync.Mutex
	refused  bool
	err      error
	revision string
	// timeshift is the window the profile is allowed.
	timeshift time.Duration
	asked     int
	canceled  bool
}

func (a *allowed) LiveAccess(ctx context.Context, _ access.Scope, _ string, _ time.Time) (livetv.LiveAccess, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked++
	if ctx.Err() != nil {
		a.canceled = true
		return livetv.LiveAccess{}, ctx.Err()
	}
	switch {
	case a.refused:
		return livetv.LiveAccess{}, livetv.ErrNotFound
	case a.err != nil:
		return livetv.LiveAccess{}, a.err
	}
	return livetv.LiveAccess{SourceID: "source-1", AccessRevision: a.revision, ProgramID: "program-1", Timeshift: a.timeshift}, nil
}

func (a *allowed) set(change func(*allowed)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change(a)
}

// logins is a login session store: signed says whether each is signed in,
// err fails every read, reads counts them.
type logins struct {
	mu     sync.Mutex
	signed map[string]bool
	err    error
	reads  int
	// gate, when set, holds every read until it is closed.
	gate chan struct{}
}

func (l *logins) active(_ context.Context, id string, _ int) (bool, error) {
	l.mu.Lock()
	l.reads++
	gate := l.gate
	l.mu.Unlock()
	if gate != nil {
		<-gate
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.signed[id], l.err
}

// keys is livetv.Credentials: the API keys that exist, err failing every
// read.
type keys struct {
	mu    sync.Mutex
	live  map[int64]bool
	err   error
	reads int
}

func (k *keys) APIKeyActive(_ context.Context, _ int, keyID int64) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reads++
	return k.live[keyID], k.err
}

// world is a live core of the merged session service and in-memory store,
// the contract's fake hub (one rendition of eight segments a channel), and
// this package's grants, guard and handler.
type world struct {
	t        testing.TB
	clock    *clock
	parts    *livetv.Parts
	sessions *session.Service
	hub      *livetvfake.Hub
	access   *allowed
	logins   *logins
	keys     *keys
	handler  *delivery.Handler
}

func newWorld(t testing.TB) *world {
	t.Helper()
	w := &world{t: t, clock: newClock(), hub: livetvfake.NewHub(4, 8), access: &allowed{revision: "rev-1"},
		logins: &logins{signed: map[string]bool{"login-1": true, "login-2": true}}, keys: &keys{live: map[int64]bool{42: true}}}
	w.parts = &livetv.Parts{Hub: w.hub, Access: w.access, Credentials: w.keys}
	w.parts.SessionStore = session.NewStore(w.clock.Now)
	grants := delivery.NewGrants(func() string { return "test-signing-secret" })
	guard := &delivery.Guard{Parts: w.parts, LoginSessions: w.logins.active, Now: w.clock.Now}
	w.parts.Grants, w.parts.FetchGuard = grants, guard
	w.sessions = session.New(session.Config{Parts: w.parts, Store: w.parts.SessionStore, Now: w.clock.Now,
		Installation: func() string { return installation }})
	w.parts.Sessions = w.sessions
	w.handler = &delivery.Handler{Grants: grants, Guard: guard, Parts: w.parts}
	w.parts.Delivery = w.handler
	return w
}

var viewer = livetv.Viewer{Scope: access.Scope{UserID: 7, ProfileID: "profile-1"}, LoginSessionID: "login-1", PlayerInstanceID: "tv"}

// start starts a session on channel and answers it with its master path.
func (w *world) start(channel, attempt string, who livetv.Viewer) (livetv.Session, string) {
	w.t.Helper()
	started, err := w.sessions.Start(w.t.Context(), livetv.StartRequest{Viewer: who, ChannelID: channel,
		InstallationID: installation, AttemptID: attempt})
	if err != nil {
		w.t.Fatalf("start %s: %v", attempt, err)
	}
	return started, started.MasterPath.Reveal()
}

func (w *world) fetch(method, path string, header ...string) *httptest.ResponseRecorder {
	w.t.Helper()
	req := httptest.NewRequestWithContext(w.t.Context(), method, "http://server.example.test/", nil)
	req.URL.Path, req.URL.RawQuery, _ = strings.Cut(path, "?")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Cache-Control"); got != livetv.DeliveryCache {
		w.t.Errorf("%s %s: Cache-Control %q", method, path, got)
	}
	// A refusal is named for the route, which writes its problem; it has no
	// body of the handler's.
	if refused := rec.Code >= http.StatusBadRequest && rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusRequestedRangeNotSatisfiable; refused &&
		(rec.Header().Get(livetv.DeliveryRefusalHeader) == "" || rec.Body.Len() != 0) {
		w.t.Errorf("%s %s: refused %d without its name (%q) or with a body", method, path, rec.Code, rec.Header().Get(livetv.DeliveryRefusalHeader))
	}
	return rec
}

func (w *world) status(path string) int { return w.fetch(http.MethodGet, path).Code }

func (w *world) ended(id string) livetv.Session {
	w.t.Helper()
	got, err := w.parts.SessionStore.Get(w.t.Context(), id)
	if err != nil {
		w.t.Fatalf("session %s: %v", id, err)
	}
	return got
}

// paths is a session's three delivery paths: master, media, a segment in
// its window.
func paths(master string) (string, string, string) {
	base := strings.TrimSuffix(master, livetv.MasterName)
	return master, base + "e/1/" + livetv.MediaName, base + "e/1/seg_000008.ts"
}

// TestAPlayerFetchesItsSessionAndKeepsItAlive starts a session and fetches
// its master playlist, media playlist and a segment: the content types, the
// lengths, a range and HEAD. Fetches alone keep the session past the expiry
// it would reach without them.
func TestAPlayerFetchesItsSessionAndKeepsItAlive(t *testing.T) {
	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	masterPath, media, segment := paths(master)

	got := w.fetch(http.MethodGet, masterPath)
	if got.Code != http.StatusOK || got.Header().Get("Content-Type") != livetv.ContentTypeHLS ||
		got.Header().Get("Content-Length") != strconv.Itoa(got.Body.Len()) || !strings.Contains(got.Body.String(), "e/1/"+livetv.MediaName) {
		t.Fatalf("master: %d %v %q", got.Code, got.Header(), got.Body)
	}
	got = w.fetch(http.MethodGet, media)
	if got.Code != http.StatusOK || got.Header().Get("Content-Type") != livetv.ContentTypeHLS || !strings.Contains(got.Body.String(), "seg_000008.ts") {
		t.Fatalf("media playlist: %d %q", got.Code, got.Body)
	}
	got = w.fetch(http.MethodGet, segment)
	if got.Code != http.StatusOK || got.Header().Get("Content-Type") != livetv.ContentTypeTS || got.Body.String() != "data" ||
		got.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("segment: %d %v %q", got.Code, got.Header(), got.Body)
	}
	got = w.fetch(http.MethodGet, segment, "Range", "bytes=1-2")
	if got.Code != http.StatusPartialContent || got.Body.String() != "at" || got.Header().Get("Content-Range") != "bytes 1-2/4" {
		t.Fatalf("a range of the segment: %d %v %q", got.Code, got.Header(), got.Body)
	}
	got = w.fetch(http.MethodGet, segment, "Range", "bytes=9-")
	if got.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("a range past the end: %d", got.Code)
	}
	for _, path := range []string{masterPath, media, segment} {
		got = w.fetch(http.MethodHead, path)
		if got.Code != http.StatusOK || got.Body.Len() != 0 || got.Header().Get("Content-Length") == "" {
			t.Fatalf("HEAD %s: %d %v %d bytes", path, got.Code, got.Header(), got.Body.Len())
		}
	}

	// Three times the expiry passes, each time with a fetch just before it.
	for range 3 {
		w.clock.Advance(livetv.SessionExpiry - time.Second)
		if code := w.status(segment); code != http.StatusOK {
			t.Fatalf("a fetch before expiry: %d", code)
		}
	}
	if live := w.ended(started.ID); live.State == livetv.SessionEnded || !live.ExpiresAt.After(w.clock.Now().Add(livetv.SessionExpiry-time.Second)) {
		t.Fatalf("after fetches: %+v", live)
	}
	// Without one, it expires.
	w.clock.Advance(livetv.SessionExpiry)
	for _, path := range []string{masterPath, media, segment} {
		if code := w.status(path); code != http.StatusGone {
			t.Errorf("%s after expiry: %d, want 410", path, code)
		}
	}
}

// TestEachMissHasItsAnswer: the statuses of every way a fetch can miss,
// none of them kept by a cache.
func TestEachMissHasItsAnswer(t *testing.T) {
	w := newWorld(t)
	_, master := w.start("ch-1", "a1", viewer)
	masterPath, media, _ := paths(master)
	base := strings.TrimSuffix(master, livetv.MasterName)

	for path, want := range map[string]int{
		base + "e/1/seg_000001.ts": http.StatusNotFound, // left the live-edge window this session is held to
		base + "e/1/seg_000009.ts": http.StatusNotFound, // not written yet
		base + "e/1/nothing.ts":    http.StatusNotFound,
		base + "e/0/index.m3u8":    http.StatusNotFound,
		base + "e/1/":              http.StatusNotFound,
		base + "e/1":               http.StatusNotFound,
		base:                       http.StatusNotFound,
	} {
		if code := w.status(path); code != want {
			t.Errorf("%s: %d, want %d", strings.TrimPrefix(path, base), code, want)
		}
	}

	// A packaging restart retires epoch 1: its playlist and segments are
	// gone, and the master names epoch 2.
	rendition, err := w.hub.Rendition(w.ended(w.firstSession()).IngestID)
	if err != nil {
		t.Fatal(err)
	}
	rendition.(*livetvfake.Rendition).Restart()
	if code := w.status(media); code != http.StatusGone {
		t.Errorf("a retired epoch's playlist: %d, want 410", code)
	}
	if code := w.status(base + "e/1/seg_000008.ts"); code != http.StatusGone {
		t.Errorf("a retired epoch's segment: %d, want 410", code)
	}
	if got := w.fetch(http.MethodGet, masterPath); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "e/2/") {
		t.Errorf("the master after a restart: %d %q", got.Code, got.Body)
	}
	if code := w.status(base + "e/2/seg_000008.ts"); code != http.StatusOK {
		t.Errorf("the new epoch's segment: %d", code)
	}

	// The player was moved to an output that is starting: the address it has
	// is of no use to it any more, and the master says to wait.
	w.parts.Hub = startingHub{w.hub}
	if code := w.status(base + "e/2/" + livetv.MediaName); code != http.StatusGone {
		t.Errorf("a playlist of the output it was moved from: %d, want 410", code)
	}
	if code := w.status(masterPath); code != http.StatusServiceUnavailable {
		t.Errorf("the master while its output starts: %d, want 503", code)
	}
	w.parts.Hub = w.hub

	// A refusal of the 503 kind says when to ask again.
	w.access.set(func(a *allowed) { a.err = errors.New("the lineup could not be read") })
	got := w.fetch(http.MethodGet, masterPath)
	if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") != "1" {
		t.Errorf("a fetch that could not be checked: %d %v", got.Code, got.Header())
	}
}

// startingHub is the fake hub while the output of its sessions starts.
type startingHub struct{ *livetvfake.Hub }

func (startingHub) SessionRendition(string) (livetv.Rendition, error) {
	return nil, livetv.ErrOutputStarting
}

func (w *world) firstSession() string {
	sessions, _ := w.parts.SessionStore.List(w.t.Context(), livetv.SessionFilter{})
	if len(sessions) == 0 {
		w.t.Fatal("no session")
	}
	return sessions[0].ID
}

// TestAGrantOpensItsOwnSessionOnly: a stopped session's grant, replayed, is
// refused on every path; a grant cut short, altered or made up is unknown;
// and one session's grant never serves another's stream.
func TestAGrantOpensItsOwnSessionOnly(t *testing.T) {
	w := newWorld(t)
	first, master := w.start("ch-1", "a1", viewer)
	other := viewer
	other.Scope.ProfileID, other.PlayerInstanceID = "profile-2", "phone"
	second, otherMaster := w.start("ch-2", "a2", other)
	masterPath, media, segment := paths(master)
	grant := strings.TrimSuffix(strings.TrimPrefix(master, livetv.DeliveryPrefix), "/"+livetv.MasterName)
	otherGrant := strings.TrimSuffix(strings.TrimPrefix(otherMaster, livetv.DeliveryPrefix), "/"+livetv.MasterName)

	for name, g := range map[string]string{"cut short": grant[:len(grant)-3], "altered": grant[:10] + "x" + grant[11:],
		"made up": strings.Repeat("A", len(grant)), "the session's id": first.ID} {
		if code := w.status(livetv.DeliveryPrefix + g + "/" + livetv.MasterName); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", name, code)
		}
	}
	// The other session's grant reaches the other session's channel and
	// nothing of this one's.
	if got := w.fetch(http.MethodGet, livetv.DeliveryPrefix+otherGrant+"/"+livetv.MasterName); got.Code != http.StatusOK {
		t.Fatalf("the other session's master: %d", got.Code)
	}
	if first.IngestID == second.IngestID {
		t.Fatal("two channels share an ingest")
	}

	if err := w.sessions.Stop(t.Context(), viewer, first.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{masterPath, media, segment} {
		if code := w.status(path); code != http.StatusGone {
			t.Errorf("%s replayed after stop: %d, want 410", path, code)
		}
	}
	if got := w.fetch(http.MethodGet, livetv.DeliveryPrefix+otherGrant+"/"+livetv.MasterName); got.Code != http.StatusOK {
		t.Fatalf("the other session after this one stopped: %d", got.Code)
	}
	// Long after, with the record gone, it is still refused.
	w.clock.Advance(3 * livetv.SessionExpiry)
	if code := w.status(masterPath); code != http.StatusGone {
		t.Errorf("a grant whose session record is gone: %d, want 410", code)
	}
}

// TestAccessDecidesEveryFetch: a profile refused the channel ends the
// session at its next fetch as access_changed; a read that fails answers
// 503 and ends nothing; a new access revision is taken on.
func TestAccessDecidesEveryFetch(t *testing.T) {
	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	_, media, segment := paths(master)

	w.access.set(func(a *allowed) { a.err = errors.New("the lineup could not be read") })
	before := w.ended(started.ID).ExpiresAt
	w.clock.Advance(time.Second)
	for _, path := range []string{master, media, segment} {
		if got := w.fetch(http.MethodGet, path); got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" {
			t.Errorf("%s while access cannot be read: %d %v, want 503 with Retry-After", path, got.Code, got.Header())
		}
	}
	if _, err := w.parts.FetchGuard.Authorize(t.Context(), started.ID); !errors.Is(err, livetv.ErrCheckUnavailable) {
		t.Errorf("the guard's answer to a failed read: %v, want livetv.ErrCheckUnavailable", err)
	}
	if live := w.ended(started.ID); live.State == livetv.SessionEnded || !live.ExpiresAt.Equal(before) {
		t.Fatalf("a failed read ended or extended the session: %+v (expiry was %v)", live, before)
	}
	w.access.set(func(a *allowed) { a.err, a.revision = nil, "rev-2" })
	if code := w.status(segment); code != http.StatusOK {
		t.Fatalf("once access reads again: %d", code)
	}
	if live := w.ended(started.ID); live.AccessRevision != "rev-2" {
		t.Errorf("the session kept revision %q after access admitted it under rev-2", live.AccessRevision)
	}

	w.access.set(func(a *allowed) { a.refused = true })
	if code := w.status(segment); code != http.StatusGone {
		t.Fatalf("a fetch the profile may no longer make: %d, want 410", code)
	}
	if ended := w.ended(started.ID); ended.State != livetv.SessionEnded || ended.EndReason != livetv.EndAccessChanged {
		t.Fatalf("after access refused: %+v", ended)
	}
	if len(w.hub.Attached()) != 0 {
		t.Errorf("the ended session is still attached: %v", w.hub.Attached())
	}
}

// TestASignedOutLoginSessionEndsItsLiveSession: the login session is read
// at most every LoginFresh; once it is signed out the next fetch after that
// ends the session as signed_out. A read that fails ends nothing.
func TestASignedOutLoginSessionEndsItsLiveSession(t *testing.T) {
	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	for range 5 {
		if code := w.status(segment); code != http.StatusOK {
			t.Fatalf("fetch: %d", code)
		}
	}
	if w.logins.reads != 1 {
		t.Errorf("5 fetches within %s read the login session %d times", delivery.LoginFresh, w.logins.reads)
	}
	w.logins.err = errors.New("the database is down")
	w.clock.Advance(delivery.LoginFresh)
	if code := w.status(segment); code != http.StatusServiceUnavailable {
		t.Fatalf("a login session that could not be read: %d, want 503", code)
	}
	w.logins.err = nil
	w.logins.signed["login-1"] = false
	if code := w.status(segment); code != http.StatusGone {
		t.Fatalf("a signed-out login session: %d, want 410", code)
	}
	if ended := w.ended(started.ID); ended.EndReason != livetv.EndSignedOut {
		t.Fatalf("after sign-out: %+v", ended)
	}
}

// TestACanceledFetchFailsNothing: a player that gives up on a segment
// request does not reach the checks with its canceled context, so a
// canceled fetch is not a failed one and ends nothing.
func TestACanceledFetchFailsNothing(t *testing.T) {
	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://server.example.test/", nil)
	req.URL.Path = segment
	w.handler.ServeHTTP(httptest.NewRecorder(), req)
	if w.access.canceled {
		t.Fatal("access was asked with the fetch's canceled context")
	}
	if live := w.ended(started.ID); live.State == livetv.SessionEnded {
		t.Fatalf("a canceled fetch ended the session: %+v", live)
	}
	if code := w.status(segment); code != http.StatusOK {
		t.Fatalf("the next fetch: %d", code)
	}
}

// TestHostileRequestsReachNothing sends what a scanner or an attacker
// holding a valid grant would: dot segments and encoded slashes in each
// element, absolute and odd names, very long paths, and every method. None
// is answered 200, none panics, and none reaches the rendition with a name
// it did not list.
func TestHostileRequestsReachNothing(t *testing.T) {
	w := newWorld(t)
	_, master := w.start("ch-1", "a1", viewer)
	grant := strings.TrimSuffix(strings.TrimPrefix(master, livetv.DeliveryPrefix), "/"+livetv.MasterName)
	base := livetv.DeliveryPrefix + grant + "/"
	long := strings.Repeat("a", 1<<16)

	hostile := []string{
		livetv.DeliveryPrefix + "../" + grant + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant[:8] + "\n" + grant[8:] + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant[:8] + "\r\n" + grant[8:] + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "\n/" + livetv.MasterName,
		livetv.DeliveryPrefix + ".." + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant + "/../" + grant + "/" + livetv.MasterName,
		base + "e/../e/1/index.m3u8",
		base + "e/1/../1/index.m3u8",
		base + "e/1/../../" + livetv.MasterName,
		base + "e/1/..",
		base + "e/1/.",
		base + "e/1/../../../../../../etc/passwd",
		base + "e/1/..%2F..%2Fetc%2Fpasswd",
		base + "e/1/seg_000008.ts/",
		base + "e/1/seg_000008.ts/x",
		base + "e/1//seg_000008.ts",
		base + "e//1/seg_000008.ts",
		base + "e/1/.seg_000008.ts",
		base + "e/1/seg_000008.ts%00",
		base + "e/1/seg_000008.ts\x00",
		base + "e/1/\\seg_000008.ts",
		base + "e/1/seg_000008.ts;x",
		base + "e/01/index.m3u8",
		base + "e/+1/index.m3u8",
		base + "e/-1/index.m3u8",
		base + "e/1e0/index.m3u8",
		base + "e/99999999999999999999/index.m3u8",
		base + "e/9223372036854775808/index.m3u8",
		base + "E/1/index.m3u8",
		base + "e/1/INDEX.M3U8",
		base + "MASTER.M3U8",
		base + livetv.MasterName + "/",
		base + livetv.MasterName + "/x",
		base + "e/1/" + long,
		base + long,
		livetv.DeliveryPrefix + long + "/" + livetv.MasterName,
		livetv.DeliveryPrefix + grant,
		livetv.DeliveryPrefix,
		livetv.DeliveryPrefix + "/" + livetv.MasterName,
		"/api/v2/tv/live/x/" + grant + "/" + livetv.MasterName,
	}
	for _, path := range hostile {
		got := w.fetch(http.MethodGet, path)
		if got.Code == http.StatusOK || got.Code == http.StatusPartialContent {
			t.Errorf("%q answered %d", trim(path), got.Code)
		}
	}
	// "e/01" is not epoch 1: one epoch, one spelling.
	if code := w.status(base + "e/1/index.m3u8"); code != http.StatusOK {
		t.Fatalf("the plain media playlist: %d", code)
	}
	// An encoded slash is one element to the router and two once decoded:
	// the handler reads the decoded path, so it is no path at all.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://server.example.test"+base+"e%2F1%2Fseg_000008.ts", nil)
	rec := httptest.NewRecorder()
	w.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("an encoded slash: %d", rec.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions, "PROPFIND", "TRACE", "CONNECT", "BREW"} {
		got := w.fetch(method, base+"e/1/seg_000008.ts")
		if got.Code != http.StatusMethodNotAllowed || got.Body.Len() != 0 {
			t.Errorf("%s: %d %q", method, got.Code, got.Body)
		}
	}
}

func trim(path string) string {
	if len(path) > 120 {
		return path[:120] + "…"
	}
	return path
}

// TestDeliveryLogsNoPathOrGrant: what the handler logs of a fetch it could
// not serve names the session, never the request's path or its grant.
func TestDeliveryLogsNoPathOrGrant(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	grant := strings.TrimSuffix(strings.TrimPrefix(master, livetv.DeliveryPrefix), "/"+livetv.MasterName)
	w.access.set(func(a *allowed) { a.err = errors.New("the lineup could not be read") })
	_, media, segment := paths(master)
	for _, path := range []string{master, media, segment, livetv.DeliveryPrefix + grant + "x/" + livetv.MasterName} {
		w.status(path)
	}
	out := logs.String()
	if !strings.Contains(out, started.ID) {
		t.Fatalf("the failed check was not logged with its session:\n%s", out)
	}
	if strings.Contains(out, grant) || strings.Contains(out, livetv.DeliveryPrefix) || strings.Contains(out, "seg_") {
		t.Fatalf("the log holds a path or a grant:\n%s", out)
	}
}

// BenchmarkFetchGuard is the cost a fetch adds before its bytes: the grant,
// the session record, the login session and Access (both answered from
// memory, as they are within their 4 seconds), and the touch.
func BenchmarkFetchGuard(b *testing.B) {
	w := newWorld(b)
	started, master := w.start("ch-1", "a1", viewer)
	grant := strings.TrimSuffix(strings.TrimPrefix(master, livetv.DeliveryPrefix), "/"+livetv.MasterName)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		id, err := w.parts.Grants.Verify(grant)
		if err != nil || id != started.ID {
			b.Fatal(err)
		}
		if _, err := w.parts.FetchGuard.Authorize(ctx, id); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSegmentFetch is a whole segment fetch through the handler: the
// guard, the window check and serving four bytes.
func BenchmarkSegmentFetch(b *testing.B) {
	w := newWorld(b)
	_, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	req := httptest.NewRequest(http.MethodGet, "http://server.example.test/", nil)
	req.URL.Path = segment
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		w.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatal(rec.Code)
		}
	}
}

// TestARestrictedProfileLosesItsWindowAtOnce: a profile that may rewind
// 30 minutes is given a limit while a program it may still watch is on
// air. Access admits it again with no window; the next fetch serves only
// the live edge, and the segments behind it, which may hold a program it
// may no longer watch, are not served. Lifting the limit does not widen a
// running session again.
func TestARestrictedProfileLosesItsWindowAtOnce(t *testing.T) {
	w := newWorld(t)
	w.access.set(func(a *allowed) { a.timeshift = 30 * time.Minute })
	started, master := w.start("ch-1", "a1", viewer)
	_, media, _ := paths(master)
	behind := strings.TrimSuffix(master, livetv.MasterName) + "e/1/seg_000001.ts"
	if started.Timeshift != 30*time.Minute || w.status(behind) != http.StatusOK {
		t.Fatalf("before the limit: window %v, the oldest segment %d", started.Timeshift, w.status(behind))
	}

	w.access.set(func(a *allowed) { a.timeshift, a.revision = 0, "rev-limited" })
	if got := w.fetch(http.MethodGet, media); got.Code != http.StatusOK || strings.Contains(got.Body.String(), "seg_000001.ts") {
		t.Fatalf("the first playlist after the limit: %d %q", got.Code, got.Body)
	}
	if code := w.status(behind); code != http.StatusNotFound {
		t.Fatalf("a segment behind the live edge after the limit: %d, want 404", code)
	}
	if live := w.ended(started.ID); live.Timeshift != 0 || live.AccessRevision != "rev-limited" || live.State == livetv.SessionEnded {
		t.Fatalf("after the limit: %+v", live)
	}

	w.access.set(func(a *allowed) { a.timeshift, a.revision = 30*time.Minute, "rev-lifted" })
	if code := w.status(behind); code != http.StatusNotFound {
		t.Errorf("the window widened again mid-session: %d", code)
	}
	if live := w.ended(started.ID); live.Timeshift != 0 {
		t.Errorf("the session's window after the limit was lifted: %v", live.Timeshift)
	}
}

// TestASessionWithNoCredentialIsNotDelivered: a session with neither a
// login session nor an API key has nothing a fetch can check, so nothing
// would ever end it with its credential. It is refused and ended.
func TestASessionWithNoCredentialIsNotDelivered(t *testing.T) {
	w := newWorld(t)
	keyless := viewer
	keyless.LoginSessionID = ""
	started, master := w.start("ch-1", "a1", keyless)
	if code := w.status(master); code != http.StatusGone {
		t.Fatalf("a session with no credential: %d, want 410", code)
	}
	if ended := w.ended(started.ID); ended.State != livetv.SessionEnded || ended.EndReason != livetv.EndSignedOut {
		t.Fatalf("the session after its fetch: %+v", ended)
	}
}

// TestASessionOfAnAPIKeyEndsWithItsKey: a session started with an API key
// is delivered while the key exists, and ends at the first fetch after its
// answer lapses once the key is gone. A key that cannot be read answers 503
// and ends nothing.
func TestASessionOfAnAPIKeyEndsWithItsKey(t *testing.T) {
	w := newWorld(t)
	keyed := viewer
	keyed.LoginSessionID, keyed.APIKeyID = "", 42
	started, master := w.start("ch-1", "a1", keyed)
	for range 3 {
		if code := w.status(master); code != http.StatusOK {
			t.Fatalf("a session of a live key: %d", code)
		}
	}
	if w.keys.reads != 1 {
		t.Errorf("3 fetches within %s read the key %d times", delivery.LoginFresh, w.keys.reads)
	}
	w.keys.err = errors.New("the database is down")
	w.clock.Advance(delivery.LoginFresh)
	if code := w.status(master); code != http.StatusServiceUnavailable {
		t.Fatalf("a key that could not be read: %d, want 503", code)
	}
	w.keys.err = nil
	delete(w.keys.live, 42)
	if code := w.status(master); code != http.StatusGone {
		t.Fatalf("a deleted key: %d, want 410", code)
	}
	if ended := w.ended(started.ID); ended.EndReason != livetv.EndSignedOut {
		t.Fatalf("after the key was deleted: %+v", ended)
	}
}

// zeros is a segment of n zero bytes that records its close.
type zeros struct {
	*io.SectionReader
	closed *atomic.Int32
}

func (z zeros) Close() error { z.closed.Add(1); return nil }

type zeroReaderAt struct{}

func (zeroReaderAt) ReadAt(p []byte, _ int64) (int, error) { clear(p); return len(p), nil }

// bigSegments is a rendition whose every segment is n bytes long.
type bigSegments struct {
	livetv.Rendition
	n              int64
	opened, closed *atomic.Int32
}

func (b bigSegments) OpenSegment(ctx context.Context, epoch int64, name string) (livetv.Segment, error) {
	if _, err := b.Rendition.OpenSegment(ctx, epoch, name); err != nil {
		return livetv.Segment{}, err
	}
	b.opened.Add(1)
	return livetv.Segment{ReadSeekCloser: zeros{io.NewSectionReader(zeroReaderAt{}, 0, b.n), b.closed}, Size: b.n, ContentType: livetv.ContentTypeTS}, nil
}

// bigHub is the fake hub with its renditions' segments made big.
type bigHub struct {
	*livetvfake.Hub
	segments bigSegments
}

func (h bigHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.Hub.SessionRendition(sessionID)
	if err != nil {
		return nil, err
	}
	b := h.segments
	b.Rendition = r
	return b, nil
}

// serveBig starts a server of the world's handler whose segments are a
// gigabyte each, and answers its address and the open and close counts.
func (w *world) serveBig() (string, *atomic.Int32, *atomic.Int32) {
	opened, closed := new(atomic.Int32), new(atomic.Int32)
	w.parts.Hub = bigHub{Hub: w.hub, segments: bigSegments{n: 1 << 30, opened: opened, closed: closed}}
	server := httptest.NewServer(w.handler)
	w.t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://"), opened, closed
}

// fileSegments is a rendition whose segments are one file on disk, as the
// packager's are, and its hub.
type fileSegments struct {
	livetv.Rendition
	path string
}

func (f fileSegments) OpenSegment(context.Context, int64, string) (livetv.Segment, error) {
	file, err := os.Open(f.path)
	return livetv.Segment{ReadSeekCloser: file, Size: 4, ContentType: livetv.ContentTypeTS}, err
}

type fileHub struct {
	*livetvfake.Hub
	path string
}

func (h fileHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.Hub.SessionRendition(sessionID)
	return fileSegments{r, h.path}, err
}

// connection is a response of a server's connection, which can send a file
// without reading it (io.ReaderFrom), and notes whether it was given one.
type connection struct {
	*httptest.ResponseRecorder
	file bool
}

func (c *connection) ReadFrom(src io.Reader) (int64, error) {
	if limited, ok := src.(*io.LimitedReader); ok {
		_, c.file = limited.R.(syscall.Conn)
	}
	return io.Copy(c.ResponseRecorder, src)
}

// A segment on disk goes out as the file it is, which the kernel sends by
// itself, and not through a buffer for every viewer.
func TestASegmentOnDiskIsSentAsAFile(t *testing.T) {
	w := newWorld(t)
	_, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	path := filepath.Join(t.TempDir(), "seg.ts")
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.parts.Hub = fileHub{w.hub, path}
	out := &connection{ResponseRecorder: httptest.NewRecorder()}
	w.handler.ServeHTTP(out, httptest.NewRequestWithContext(t.Context(), http.MethodGet, segment, nil))
	if out.Code != http.StatusOK || out.Body.String() != "data" || !out.file {
		t.Fatalf("answered %d %q, as a file: %v", out.Code, out.Body, out.file)
	}
}

// stall asks for path over a connection that then reads nothing.
func stall(t *testing.T, address, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: server.example.test\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	return conn
}

// within waits for cond, which reads observable state, for up to d.
func within(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state: a server's handler on its own goroutine.
	}
	return true
}

// TestAStalledReaderIsLetGo: a player that stops reading a segment holds
// its connection and the segment's file only for SegmentWriteTimeout, not
// for the server's write timeout.
func TestAStalledReaderIsLetGo(t *testing.T) {
	w := newWorld(t)
	w.handler.SegmentWriteTimeout = 300 * time.Millisecond
	_, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	address, opened, closed := w.serveBig()
	stall(t, address, segment)
	if !within(5*time.Second, func() bool { return opened.Load() == 1 }) {
		t.Fatal("the segment was never opened")
	}
	if !within(5*time.Second, func() bool { return closed.Load() == 1 }) {
		t.Fatal("a stalled reader still holds its segment 5 s later")
	}
}

// TestASessionsSegmentFetchesAreBounded: past MaxSegmentFetches at once,
// a session's next segment fetch is answered 503 to try again, and once the
// stalled ones are let go a fetch is served.
func TestASessionsSegmentFetchesAreBounded(t *testing.T) {
	w := newWorld(t)
	w.handler.SegmentWriteTimeout = time.Minute
	_, master := w.start("ch-1", "a1", viewer)
	_, _, segment := paths(master)
	address, opened, closed := w.serveBig()
	var held []net.Conn
	for range delivery.MaxSegmentFetches {
		held = append(held, stall(t, address, segment))
	}
	if !within(5*time.Second, func() bool { return opened.Load() == delivery.MaxSegmentFetches }) {
		t.Fatalf("%d of %d stalled fetches opened their segment", opened.Load(), delivery.MaxSegmentFetches)
	}
	get := func() (int, http.Header) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+segment, nil)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode, response.Header
	}
	if code, header := get(); code != http.StatusServiceUnavailable || header.Get("Retry-After") == "" {
		t.Fatalf("one fetch past the bound: %d %v, want 503 with Retry-After", code, header)
	}
	for _, conn := range held {
		_ = conn.Close()
	}
	if !within(5*time.Second, func() bool { return closed.Load() >= delivery.MaxSegmentFetches }) {
		t.Fatal("the stalled fetches were not let go once their players left")
	}
	if code, _ := get(); code != http.StatusOK {
		t.Fatalf("a fetch once the others ended: %d", code)
	}
}

// TestALapsedLoginAnswerIsReadOnce: when the login session's answer lapses
// under concurrent fetches, one read is made and the others wait for it.
func TestALapsedLoginAnswerIsReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		started, _ := w.start("ch-1", "a1", viewer)
		if _, err := w.parts.FetchGuard.Authorize(t.Context(), started.ID); err != nil {
			t.Fatal(err)
		}
		w.clock.Advance(delivery.LoginFresh)
		gate := make(chan struct{})
		w.logins.mu.Lock()
		w.logins.reads, w.logins.gate = 0, gate
		w.logins.mu.Unlock()
		var done sync.WaitGroup
		for range 8 {
			done.Go(func() {
				if _, err := w.parts.FetchGuard.Authorize(context.Background(), started.ID); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		close(gate)
		done.Wait()
		if w.logins.reads != 1 {
			t.Fatalf("8 fetches after the answer lapsed read the login session %d times", w.logins.reads)
		}
	})
}

// TestASegmentThatLeftTheWindowIsServedToAPlayerThatWasShownIt: a player
// fetches the segments of the playlist it holds; one that left the window
// since, while the rendition still keeps it, is served to it. One the
// player's last playlist never listed is not, nor anything once its
// window changed (TestARestrictedProfileLosesItsWindowAtOnce).
func TestASegmentThatLeftTheWindowIsServedToAPlayerThatWasShownIt(t *testing.T) {
	for _, extension := range []string{".ts", ".m4s"} {
		t.Run(extension, func(t *testing.T) {
			w := newWorld(t)
			started, master := w.start("ch-1", "a1", viewer)
			running, err := w.hub.Rendition(w.ended(started.ID).IngestID)
			if err != nil {
				t.Fatal(err)
			}
			rendition := running.(*livetvfake.Rendition)
			rendition.MP4 = extension == ".m4s"
			_, media, _ := paths(master)
			if got := w.fetch(http.MethodGet, media); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "seg_000003"+extension) {
				t.Fatalf("the media playlist: %d %q", got.Code, got.Body)
			}
			rendition.Segments = 10 // two more: 3 and 4 leave the live edge
			base := strings.TrimSuffix(master, livetv.MasterName) + "e/1/"
			if code := w.status(base + "seg_000003" + extension); code != http.StatusOK {
				t.Fatalf("a segment the player's playlist listed: %d, want 200", code)
			}
			if code := w.status(base + "seg_000002" + extension); code != http.StatusNotFound {
				t.Fatalf("a segment it never listed: %d, want 404", code)
			}
			if !rendition.MP4 {
				return
			}
			// The sound of an H.265 copy is a track of its own, and held to the
			// same window.
			list := w.fetch(http.MethodGet, base+livetv.SoundName)
			if body := list.Body.String(); list.Code != http.StatusOK || !strings.Contains(body, "\nsound_seg_000005.m4s\n") || strings.Contains(body, "\nseg_") {
				t.Fatalf("the playlist of the sound: %d %q", list.Code, body)
			}
			if got := w.fetch(http.MethodGet, base+"sound_seg_000005.m4s"); got.Code != http.StatusOK || got.Header().Get("Content-Type") != "audio/mp4" {
				t.Fatalf("a segment's sound: %d %v", got.Code, got.Header())
			}
			if code := w.status(base + "sound_seg_000002.m4s"); code != http.StatusNotFound {
				t.Fatalf("the sound of a segment it never listed: %d, want 404", code)
			}
			// It reads the two playlists at different times. The later one says
			// nothing about the other.
			for _, order := range [][2]string{{livetv.MediaName, livetv.SoundName}, {livetv.SoundName, livetv.MediaName}} {
				list := w.fetch(http.MethodGet, base+order[0]).Body.String()
				rendition.Segments++
				w.fetch(http.MethodGet, base+order[1])
				for line := range strings.Lines(list) {
					if name := strings.TrimSpace(line); name != "" && name[0] != '#' {
						if code := w.status(base + name); code != http.StatusOK {
							t.Errorf("%s, which %s listed: %d once %s was read", name, order[0], code, order[1])
						}
					}
				}
			}
		})
	}
}

// TestAnInitFileIsServed: MP4 segments play only after the init file their
// playlist names, which is no segment and in no window. One the rendition
// does not have is unknown, as is any for transport stream segments.
func TestAnInitFileIsServed(t *testing.T) {
	w := newWorld(t)
	started, master := w.start("ch-1", "a1", viewer)
	base := strings.TrimSuffix(master, livetv.MasterName) + "e/1/"
	if code := w.status(base + "init_000001.mp4"); code != http.StatusNotFound {
		t.Fatalf("an init file of transport stream segments: %d, want 404", code)
	}
	running, err := w.hub.Rendition(w.ended(started.ID).IngestID)
	if err != nil {
		t.Fatal(err)
	}
	running.(*livetvfake.Rendition).MP4 = true
	if got := w.fetch(http.MethodGet, base+"init_000001.mp4"); got.Code != http.StatusOK || got.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("the init file: %d %v", got.Code, got.Header())
	}
	if got := w.fetch(http.MethodGet, base+"sound_init_000001.mp4"); got.Code != http.StatusOK || got.Header().Get("Content-Type") != "audio/mp4" {
		t.Fatalf("the sound's init file: %d %v", got.Code, got.Header())
	}
	if code := w.status(base + "init_000002.mp4"); code != http.StatusNotFound {
		t.Fatalf("an init file nobody wrote: %d, want 404", code)
	}
}

var (
	holdBackTag = regexp.MustCompile(`#EXT-X-SERVER-CONTROL:HOLD-BACK=(.*)\n`)
	startTag    = regexp.MustCompile(`#EXT-X-START:TIME-OFFSET=-(.*)\n`)
)

// AVPlayer ends a channel whose playlist changes its hold-back, whatever it has
// loaded ahead (livetv.HoldBackAt). What a channel is measured to need does
// change. So an address keeps to the hold-back it was given, as segments come
// and also where a session may not rewind. EXT-X-START and the address that the
// master gives next say the new number. The sound of an H.265 copy has a playlist
// of its own, which says what its picture's does.
func TestAPlaylistAddressKeepsItsHoldBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window time.Duration
		mp4    bool
	}{{"no window", 0, false}, {"half an hour", 30 * time.Minute, false}, {"with a sound playlist", 30 * time.Minute, true}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.access.set(func(a *allowed) { a.timeshift = tc.window })
			started, master := w.start("ch-1", "a1", viewer)
			running, err := w.hub.Rendition(w.ended(started.ID).IngestID)
			if err != nil {
				t.Fatal(err)
			}
			rendition := running.(*livetvfake.Rendition)
			rendition.MP4 = tc.mp4
			address := func() string {
				lines := strings.Fields(w.fetch(http.MethodGet, master).Body.String())
				return strings.TrimSuffix(master, livetv.MasterName) + lines[len(lines)-1]
			}
			// The sound's address in the master is that of the picture but for
			// the name.
			soundOf := func(picture string) string {
				sound := strings.Replace(picture, livetv.MediaName, livetv.SoundName, 1)
				if body := w.fetch(http.MethodGet, master).Body.String(); !strings.Contains(body, `URI="`+strings.TrimPrefix(sound, strings.TrimSuffix(master, livetv.MasterName))+`"`) {
					t.Errorf("the master does not name %s:\n%s", sound, body)
				}
				return sound
			}
			said := func(address string) (holdBack, start string) {
				body := w.fetch(http.MethodGet, address).Body.String()
				for tag, value := range map[*regexp.Regexp]*string{holdBackTag: &holdBack, startTag: &start} {
					if found := tag.FindAllStringSubmatch(body, -1); len(found) == 1 {
						*value = found[0][1]
					} else if len(found) > 1 {
						t.Errorf("%s said %d times:\n%s", tag, len(found), body)
					}
				}
				return holdBack, start
			}

			rendition.Start = 8 * time.Second
			first, sound := address(), ""
			if tc.mp4 {
				sound = soundOf(first)
			}
			for _, c := range []struct {
				start          time.Duration
				holdBack, from string
			}{{8 * time.Second, "8.0", "8.0"}, {10 * time.Second, "8.0", "10.0"}, {21 * time.Second, "8.0", "21.0"}, {0, "", ""}, {14 * time.Second, "8.0", "14.0"}} {
				rendition.Start = c.start
				rendition.Segments++
				if holdBack, start := said(first); holdBack != c.holdBack || start != c.from {
					t.Errorf("a channel that needs %v, at an address given 8 s: hold-back %q, start %q", c.start, holdBack, start)
				}
				if !tc.mp4 {
					continue
				}
				if holdBack, start := said(sound); holdBack != c.holdBack || start != c.from {
					t.Errorf("the sound of a channel that needs %v, at an address given 8 s: hold-back %q, start %q", c.start, holdBack, start)
				}
			}
			next := address()
			if tc.mp4 {
				soundOf(next)
			}
			if holdBack, _ := said(next); holdBack != "14.0" {
				t.Errorf("the address given next says %q", holdBack)
			}
			bare, _, _ := strings.Cut(first, "?")
			for _, query := range []string{"", "?behind=0", "?behind=-8", "?behind=8.5", "?behind=61", "?behind=8%0a%23EXT-X-ENDLIST"} {
				if holdBack, start := said(bare + query); holdBack != "" || start != "14.0" {
					t.Errorf("%q, which no master gives: hold-back %q, start %q", query, holdBack, start)
				}
			}

			// A new epoch is another address.
			rendition.Restart()
			if code := w.status(next); code != http.StatusGone {
				t.Errorf("the retired epoch: %d", code)
			}
			rendition.Start = 0
			if address := address(); strings.Contains(address, "?") {
				t.Errorf("a channel that needs none is given %q", address)
			}
		})
	}
}

// quickSegments is a rendition that is given in parts: the second part of
// segment 9 is made, and the third is once it is let.
type quickSegments struct {
	livetv.Rendition
	opened, third chan struct{}
}

func (q quickSegments) Opened() <-chan struct{} { return q.opened }
func (q quickSegments) QuickMaster() []byte     { return q.Master() }

func (q quickSegments) QuickPlaylist(context.Context, int64, time.Duration, livetv.Await) (livetv.Playlist, error) {
	return livetv.Playlist{Body: []byte("#EXTM3U\n#EXTINF:2.0,\nseg_000008.ts\n#EXT-X-PART:DURATION=0.25,URI=\"part_000009_01.ts\"\n#EXT-X-PRELOAD-HINT:TYPE=PART,URI=\"part_000009_02.ts\"\n")}, nil
}

func (q quickSegments) AwaitPart(ctx context.Context, _ int64, name string) bool {
	select {
	case <-q.third:
		return name == "part_000009_02.ts"
	case <-ctx.Done():
		return false
	}
}

func (q quickSegments) OpenSegment(_ context.Context, _ int64, name string) (livetv.Segment, error) {
	made := name == "part_000009_01.ts"
	select {
	case <-q.third:
		made = made || name == "part_000009_02.ts"
	default:
	}
	if !made {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	return livetv.Segment{ReadSeekCloser: zeros{io.NewSectionReader(strings.NewReader(name), 0, int64(len(name))), new(atomic.Int32)}, Size: int64(len(name)), ContentType: livetv.ContentTypeTS}, nil
}

// quickHub gives sessions such a rendition, once the channel is set up.
type quickHub struct {
	*livetvfake.Hub
	segments quickSegments
	setUp    chan struct{}
}

func (h quickHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	select {
	case <-h.setUp:
	default:
		return nil, livetv.ErrOutputStarting
	}
	r, err := h.Hub.SessionRendition(sessionID)
	h.segments.Rendition = r
	return h.segments, err
}

func (w *world) startQuick(quick bool) (quickHub, string) {
	w.t.Helper()
	hub := quickHub{Hub: w.hub, segments: quickSegments{opened: make(chan struct{}), third: make(chan struct{})}, setUp: make(chan struct{})}
	w.parts.Hub = hub
	started, err := w.sessions.Start(w.t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: "ch-1", InstallationID: installation,
		AttemptID: "a1", Capabilities: livetv.ClientCapabilities{QuickStart: quick}})
	if err != nil {
		w.t.Fatal(err)
	}
	return hub, started.MasterPath.Reveal()
}

// A channel can be set up anew under a player, when what it copied turns out not
// to play. hls.js asks for the master again after a while, and then after a longer
// one, so one that takes parts is answered when there is something to begin on.
func TestTheMasterIsHeldForAPlayerThatTakesParts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		hub, master := w.startQuick(true)
		go func() {
			time.Sleep(time.Second) //nolint:forbidigo // in a made-up clock
			close(hub.setUp)
			time.Sleep(time.Second) //nolint:forbidigo // in a made-up clock
			close(hub.segments.opened)
		}()
		asked := time.Now()
		code := w.status(master)
		if waited := time.Since(asked); code != http.StatusOK || waited < 2*time.Second || waited > 2100*time.Millisecond {
			t.Errorf("answered %d after %v, want 200 once it can begin", code, waited)
		}
	})
	for name, quick := range map[string]bool{"a channel that does not come": true, "another player": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				_, master := w.startQuick(quick)
				want := time.Duration(0)
				if quick {
					want = livetv.QuickWait
				}
				asked := time.Now()
				code := w.status(master)
				if waited := time.Since(asked); code != http.StatusServiceUnavailable || waited != want {
					t.Errorf("answered %d after %v, want 503 after %v", code, waited, want)
				}
			})
		})
	}
}

// A player that takes parts may be given a channel that has none, one packaged on
// another server or passed on as H.265. It is then told what every player is: how
// far behind to stay, once.
func TestAChannelWithoutPartsKeepsItsHoldBack(t *testing.T) {
	for name, hub := range map[string]func(w *world) livetv.Hub{
		"packaged elsewhere": func(w *world) livetv.Hub { return w.hub },
		"H.265":              func(w *world) livetv.Hub { return heldHub{Hub: w.hub} },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.access.set(func(a *allowed) { a.timeshift = time.Hour })
			w.parts.Hub = hub(w)
			started, err := w.sessions.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: "ch-1", InstallationID: installation,
				AttemptID: "a1", Capabilities: livetv.ClientCapabilities{QuickStart: true}})
			if err != nil {
				t.Fatal(err)
			}
			running, err := w.hub.Rendition(started.IngestID)
			if err != nil {
				t.Fatal(err)
			}
			running.(*livetvfake.Rendition).Start = 8 * time.Second
			master := started.MasterPath.Reveal()
			lines := strings.Fields(w.fetch(http.MethodGet, master).Body.String())
			body := w.fetch(http.MethodGet, strings.TrimSuffix(master, livetv.MasterName)+lines[len(lines)-1]).Body.String()
			if strings.Count(body, "#EXT-X-SERVER-CONTROL:") != 1 || !strings.Contains(body, "#EXT-X-SERVER-CONTROL:HOLD-BACK=8.0") {
				t.Errorf("the playlist says:\n%s", body)
			}
		})
	}
}

// The playlist of an H.265 copy names the longest target duration there could be. How far
// behind a player stays goes by the channel's own when it came, and is not told anew.
func TestAPlayerOfAnHEVCChannelStaysThreeTargetsBehind(t *testing.T) {
	w := newWorld(t)
	back := 15 * time.Second
	w.parts.Hub = heldHub{Hub: w.hub, back: &back}
	started, err := w.sessions.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: "ch-1", InstallationID: installation,
		AttemptID: "a1", Capabilities: livetv.ClientCapabilities{QuickStart: true}})
	if err != nil {
		t.Fatal(err)
	}
	running, err := w.hub.Rendition(started.IngestID)
	if err != nil {
		t.Fatal(err)
	}
	master := started.MasterPath.Reveal()
	address := func() string {
		lines := strings.Fields(w.fetch(http.MethodGet, master).Body.String())
		return strings.TrimSuffix(master, livetv.MasterName) + lines[len(lines)-1]
	}
	first := address()
	requireHoldBack := func(at, want string) {
		t.Helper()
		if body := w.fetch(http.MethodGet, at).Body.String(); strings.Count(body, "HOLD-BACK=") != 1 || !strings.Contains(body, ",HOLD-BACK="+want+"\n") {
			t.Errorf("want a hold-back of %s:\n%s", want, body)
		}
	}
	requireHoldBack(first, "15.0")
	back = 18 * time.Second
	requireHoldBack(first, "15.0")
	requireHoldBack(address(), "18.0")
	running.(*livetvfake.Rendition).Start = 20 * time.Second
	requireHoldBack(first, "15.0")
	requireHoldBack(address(), "20.0")
}

// heldHub gives sessions a copy of H.265, whose playlist can be held and lists no
// parts.
type heldHub struct {
	*livetvfake.Hub
	back *time.Duration // the playlist's HoldBack, if it has one
}

type heldRendition struct {
	livetv.Rendition
	back *time.Duration
}

func (h heldHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.Hub.SessionRendition(sessionID)
	return heldRendition{r, h.back}, err
}

func (r heldRendition) Plan() livetv.RenditionPlan {
	return livetv.RenditionPlan{VideoCodec: livetv.VideoHEVC, VideoCopy: true}
}
func (r heldRendition) Opened() <-chan struct{}                       { return r.Ready() }
func (r heldRendition) QuickMaster() []byte                           { return r.Master() }
func (r heldRendition) AwaitPart(context.Context, int64, string) bool { return false }

func (r heldRendition) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, _ livetv.Await) (livetv.Playlist, error) {
	out, err := r.Playlist(ctx, epoch, window)
	control := "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES\n"
	if r.back != nil {
		out.HoldBack, control = *r.back, "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,HOLD-BACK=6.0\n"
	}
	out.Body = bytes.Replace(out.Body, []byte("#EXT-X-TARGETDURATION"), []byte(control+"#EXT-X-TARGETDURATION"), 1)
	return out, err
}

// A part is served to the players that take parts, when their playlist lists it
// or says that it comes next. Any other name is as unknown as ever.
func TestPartsAreServedToThoseWhoAreGivenThem(t *testing.T) {
	for _, quick := range []bool{true, false} {
		w := newWorld(t)
		hub, master := w.startQuick(quick)
		close(hub.setUp)
		close(hub.segments.opened)
		close(hub.segments.third)
		base := strings.TrimSuffix(master, livetv.MasterName) + "e/1/"
		// What was in the last playlist is served for a while after it.
		if code := w.status(base + livetv.MediaName); code != http.StatusOK {
			t.Fatalf("the playlist: %d", code)
		}
		for name, given := range map[string]bool{"part_000009_01.ts": true, "part_000009_02.ts": true, "part_000009_03.ts": false, "part_000001_00.ts": false} {
			want := http.StatusNotFound
			if quick && given {
				want = http.StatusOK
			}
			if code := w.status(base + name); code != want {
				t.Errorf("%s to a player that takes parts %t: %d, want %d", name, quick, code, want)
			}
		}
	}
}

// A part that is hinted at is asked for before it is there, and answered when it is.
func TestAHintedPartIsAnsweredWhenItIsThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		hub, master := w.startQuick(true)
		close(hub.setUp)
		close(hub.segments.opened)
		go func() {
			time.Sleep(time.Second) //nolint:forbidigo // in a made-up clock
			close(hub.segments.third)
		}()
		asked := time.Now()
		code := w.status(strings.TrimSuffix(master, livetv.MasterName) + "e/1/part_000009_02.ts")
		if waited := time.Since(asked); code != http.StatusOK || waited != time.Second {
			t.Errorf("answered %d after %v, want 200 when the part is there", code, waited)
		}
	})
}

// A session can end while a request of its is held, and others go on watching the
// channel. What comes then is not for it any more.
func TestARequestThatWasHeldIsNotAnsweredToAnEndedSession(t *testing.T) {
	next := livetv.MediaName + "?_HLS_msn=9&_HLS_part=2"
	for what, tc := range map[string]struct {
		name string
		err  error // what the channel answers in the end
	}{"a part": {"part_000009_02.ts", nil}, "a part that does not come": {"part_000009_03.ts", nil}, "a playlist": {next, nil}, "a playlist of a channel that ended too": {next, livetv.ErrIngestEnded}} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				hub, master := w.startQuick(true)
				close(hub.setUp)
				close(hub.segments.opened)
				w.parts.Hub = waitingHub{hub, new(atomic.Int32), tc.err}
				answered := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					answered <- w.fetch(http.MethodGet, strings.TrimSuffix(master, livetv.MasterName)+"e/1/"+tc.name)
				}()
				synctest.Wait()
				if ended, err := w.sessions.EndFor(t.Context(), livetv.SessionFilter{ChannelID: "ch-1"}, livetv.EndStopped); err != nil || ended != 1 {
					t.Fatalf("%d sessions ended, %v", ended, err)
				}
				close(hub.segments.third)
				got := <-answered
				if why := got.Header().Get(livetv.DeliveryRefusalHeader); got.Code != http.StatusGone || why != livetv.RefusalSessionEnded {
					t.Errorf("answered %d %s, want 410 for a session that ended", got.Code, why)
				}
			})
		})
	}
}

// waitingSegments holds every playlist that asks for more until it is let go.
type waitingSegments struct {
	quickSegments
	waiting *atomic.Int32
	err     error // what they are answered then
}

func (q waitingSegments) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, at livetv.Await) (livetv.Playlist, error) {
	if at.Set {
		q.waiting.Add(1)
		<-q.third
		if q.err != nil {
			return livetv.Playlist{}, q.err
		}
	}
	return q.quickSegments.QuickPlaylist(ctx, epoch, window, at)
}

type waitingHub struct {
	quickHub
	waiting *atomic.Int32
	err     error
}

func (h waitingHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.quickHub.SessionRendition(sessionID)
	if err != nil {
		return nil, err
	}
	return waitingSegments{r.(quickSegments), h.waiting, h.err}, nil
}

// A session's requests that are held take connections, and a grant can be held by
// many: past a few, one is answered at once.
func TestASessionsHeldPlaylistsAreBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		hub, master := w.startQuick(true)
		close(hub.setUp)
		close(hub.segments.opened)
		held := waitingHub{hub, new(atomic.Int32), nil}
		w.parts.Hub = held
		path := strings.TrimSuffix(master, livetv.MasterName) + "e/1/" + livetv.MediaName + "?_HLS_msn=9&_HLS_part=2"
		var answered atomic.Int32
		for range 20 {
			go func() {
				if w.status(path) == http.StatusOK {
					answered.Add(1)
				}
			}()
		}
		synctest.Wait()
		if waiting, now := held.waiting.Load(), answered.Load(); waiting < 2 || waiting > 6 || waiting+now != 20 {
			t.Errorf("%d are held, and %d of 20 answered", waiting, now)
		}
		close(hub.segments.third)
		synctest.Wait()
		if got := answered.Load(); got != 20 {
			t.Errorf("%d of 20 were answered in the end", got)
		}
	})
}

// What a held request is answered with goes by what its session is then: it can have ended
// with the hub not told yet, and its viewer may look back less far than when they asked.
func TestARequestThatWasHeldGoesByItsSessionNow(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile func(w *world, id string) error
		code      int
		window    time.Duration
	}{
		"nothing happened": {func(*world, string) error { return nil }, http.StatusOK, time.Hour},
		"it ended": {func(w *world, id string) error {
			return w.parts.SessionStore.End(w.t.Context(), id, livetv.EndStopped)
		}, http.StatusGone, 0},
		"it may look back no more": {func(w *world, _ string) error {
			w.access.set(func(a *allowed) { a.timeshift = 0 })
			return nil
		}, http.StatusOK, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.access.set(func(a *allowed) { a.timeshift = time.Hour })
				hub, master := w.startQuick(true)
				close(hub.setUp)
				close(hub.segments.opened)
				windows := &windowsAsked{}
				w.parts.Hub = windowHub{waitingHub{hub, new(atomic.Int32), nil}, windows}
				answered := make(chan int, 1)
				go func() {
					answered <- w.status(strings.TrimSuffix(master, livetv.MasterName) + "e/1/" + livetv.MediaName + "?_HLS_msn=9&_HLS_part=2")
				}()
				synctest.Wait()
				sessions, err := w.parts.SessionStore.List(t.Context(), livetv.SessionFilter{})
				if err != nil || len(sessions) != 1 {
					t.Fatalf("%d sessions, %v", len(sessions), err)
				}
				if err := tc.meanwhile(w, sessions[0].ID); err != nil {
					t.Fatal(err)
				}
				close(hub.segments.third)
				if code := <-answered; code != tc.code {
					t.Errorf("answered %d, want %d", code, tc.code)
				}
				if last := windows.last.Load(); tc.code == http.StatusOK && time.Duration(last) != tc.window {
					t.Errorf("given a window of %v, want %v", time.Duration(last), tc.window)
				}
			})
		})
	}
}

// windowsAsked is the window that was last asked of a rendition.
type windowsAsked struct{ last atomic.Int64 }

type windowHub struct {
	waitingHub
	asked *windowsAsked
}

type windowSegments struct {
	waitingSegments
	asked *windowsAsked
}

func (h windowHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.waitingHub.SessionRendition(sessionID)
	if err != nil {
		return nil, err
	}
	return windowSegments{r.(waitingSegments), h.asked}, nil
}

func (s windowSegments) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, at livetv.Await) (livetv.Playlist, error) {
	s.asked.last.Store(int64(window))
	return s.waitingSegments.QuickPlaylist(ctx, epoch, window, at)
}

// A viewer can be moved to the channel's other output while a request of theirs is held.
// The one they left can go on for others, and is not theirs any more.
func TestARequestThatWasHeldIsNotAnsweredFromTheOutputTheViewerLeft(t *testing.T) {
	for what, name := range map[string]string{"a playlist": livetv.MediaName + "?_HLS_msn=9&_HLS_part=2", "a part": "part_000009_02.ts"} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				hub, master := w.startQuick(true)
				close(hub.setUp)
				close(hub.segments.opened)
				moved := new(atomic.Bool)
				w.parts.Hub = movingHub{waitingHub{hub, new(atomic.Int32), nil}, moved}
				answered := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					answered <- w.fetch(http.MethodGet, strings.TrimSuffix(master, livetv.MasterName)+"e/1/"+name)
				}()
				synctest.Wait()
				moved.Store(true)
				close(hub.segments.third)
				got := <-answered
				if why := got.Header().Get(livetv.DeliveryRefusalHeader); got.Code != http.StatusGone || why != livetv.RefusalEpochRetired {
					t.Errorf("answered %d %s, want 410 to load the master again", got.Code, why)
				}
			})
		})
	}
}

// movingHub gives its sessions another rendition once they were moved.
type movingHub struct {
	waitingHub
	moved *atomic.Bool
}

type otherRendition struct{ livetv.Rendition }

func (otherRendition) ID() string { return "other" }

func (h movingHub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	r, err := h.waitingHub.SessionRendition(sessionID)
	if err == nil && h.moved.Load() {
		return otherRendition{r}, nil
	}
	return r, err
}
