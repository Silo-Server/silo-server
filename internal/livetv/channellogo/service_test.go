//go:build !silo_node

package channellogo

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/h2non/bimg"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
)

type fakeCandidates struct {
	mu   sync.Mutex
	byID map[string][]Candidate
	// calls counts the reads, each of which is a database query in the
	// server.
	calls atomic.Int64
}

func (f *fakeCandidates) Candidates(_ context.Context, ids []string) (map[string][]Candidate, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string][]Candidate{}
	for _, id := range ids {
		if list, ok := f.byID[id]; ok {
			out[id] = list
		}
	}
	return out, nil
}

func (f *fakeCandidates) set(id string, list ...Candidate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[id] = list
}

// logoHost is a provider's logo host: it counts what it is asked, how many
// requests it holds at once at most, and the headers each path came with.
type logoHost struct {
	*httptest.Server
	requests, inFlight, maxInFlight atomic.Int64
	mu                              sync.Mutex
	headers                         map[string]http.Header
}

func newLogoHost(t *testing.T, handler http.HandlerFunc) *logoHost {
	t.Helper()
	h := &logoHost{headers: map[string]http.Header{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		n := h.inFlight.Add(1)
		defer h.inFlight.Add(-1)
		for {
			top := h.maxInFlight.Load()
			if n <= top || h.maxInFlight.CompareAndSwap(top, n) {
				break
			}
		}
		h.mu.Lock()
		h.headers[r.URL.Path] = r.Header.Clone()
		h.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(h.Close)
	livetvtest.AllowServers(t, h.Server)
	return h
}

func (h *logoHost) headerOf(path string) http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.headers[path]
}

func pngOf(t *testing.T, w, ht int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, ht))
	for y := range ht {
		for x := range w / 2 {
			img.Set(x, y, color.NRGBA{R: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type harness struct {
	t          *testing.T
	svc        *Service
	candidates *fakeCandidates
	logs       *bytes.Buffer
	logMu      sync.Mutex
	now        atomic.Pointer[time.Time]
	live       atomic.Bool
	liveCalls  atomic.Int64
	request    Request
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil)
}

func newHarnessWith(t *testing.T, configure func(*Config)) *harness {
	t.Helper()
	return newHarnessOf(t, func(_ *harness, cfg *Config) {
		if configure != nil {
			configure(cfg)
		}
	})
}

// newHarnessOf is newHarnessWith for a test that sets the harness up (its
// candidates, its live switch) before the service starts.
func newHarnessOf(t *testing.T, configure func(*harness, *Config)) *harness {
	t.Helper()
	h := &harness{t: t, candidates: &fakeCandidates{byID: map[string][]Candidate{}}, logs: &bytes.Buffer{}}
	now := time.Now()
	h.now.Store(&now)
	h.live.Store(true)
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		h.logMu.Lock()
		defer h.logMu.Unlock()
		return h.logs.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := Config{
		Dir: filepath.Join(t.TempDir(), "logos"), Secret: "test-secret", Candidates: h.candidates,
		Requests:    func(context.Context, Candidate) (Request, error) { return h.request, nil },
		LiveEnabled: func(context.Context) (bool, error) { h.liveCalls.Add(1); return h.live.Load(), nil },
		Log:         logger, Now: func() time.Time { return *h.now.Load() },
	}
	if configure != nil {
		configure(h, &cfg)
	}
	h.svc = New(cfg)
	if err := h.svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.svc.Close() })
	return h
}

// logText is what the service has logged so far.
func (h *harness) logText() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.logs.String()
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func playlistLogo(address string) Candidate {
	return Candidate{Address: livetv.NewSecret(address), Origin: OriginPlaylist, SourceID: "src"}
}

// get asks the route for a signed URL, adding w when set.
func (h *harness) get(rawURL, w string, header http.Header) (*httptest.ResponseRecorder, error) {
	if w != "" {
		rawURL += "&w=" + w
	}
	r := httptest.NewRequest(http.MethodGet, rawURL, nil)
	for k, v := range header {
		r.Header[k] = v
	}
	rec := httptest.NewRecorder()
	return rec, h.svc.ServeLogo(rec, r)
}

func (h *harness) urlOf(channelID string) string {
	h.t.Helper()
	u := h.svc.URLs(context.Background(), []string{channelID})[channelID]
	if u == "" {
		h.t.Fatalf("no logo URL for %s", channelID)
	}
	return u
}

func edge(t *testing.T, data []byte) (int, int) {
	t.Helper()
	size, err := bimg.NewImage(data).Size()
	if err != nil {
		t.Fatalf("served bytes are not an image: %v", err)
	}
	return size.Width, size.Height
}

// A guide page that opens cold asks for every row's logo at once, some
// rows sharing one. Each address is fetched once, never more than the host
// limit at a time, and every later view is served from disk.
func TestColdPageFetchesEachLogoOnceThenServesFromDisk(t *testing.T) {
	h := newHarness(t)
	logo, big := pngOf(t, 40, 20), pngOf(t, 600, 300)
	host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/l/big.png" {
			_, _ = w.Write(big)
			return
		}
		time.Sleep(30 * time.Millisecond) //nolint:forbidigo // a host that takes a moment, so requests overlap and the limit shows
		_, _ = w.Write(logo)
	})
	ids := []string{}
	for i := range 10 {
		id := "ch" + string(rune('a'+i))
		h.candidates.set(id, playlistLogo(host.URL+"/l/"+id+".png"))
		ids = append(ids, id)
	}
	h.candidates.set("shared1", playlistLogo(host.URL+"/l/shared.png"))
	h.candidates.set("shared2", playlistLogo(host.URL+"/l/shared.png"))
	ids = append(ids, "shared1", "shared2")

	urls := h.svc.URLs(context.Background(), ids)
	if len(urls) != len(ids) || host.requests.Load() != 0 {
		t.Fatalf("signed %d of %d, fetched %d: a list read signs every logo and fetches none", len(urls), len(ids), host.requests.Load())
	}
	for _, u := range urls {
		if strings.Contains(u, host.Listener.Addr().String()) || strings.Contains(u, "/l/") {
			t.Fatalf("URL %q carries the logo address", u)
		}
	}
	view := func() {
		var wg sync.WaitGroup
		for _, u := range urls {
			for range 3 {
				wg.Go(func() {
					rec, err := h.get(u, "", nil)
					if err != nil || rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" {
						t.Errorf("GET: %v, %d %q", err, rec.Code, rec.Header().Get("Content-Type"))
					}
				})
			}
		}
		wg.Wait()
	}
	view()
	if got := host.requests.Load(); got != 11 {
		t.Errorf("cold view made %d requests to the logo host, want 11 (one per address)", got)
	}
	if got := host.maxInFlight.Load(); got > maxPerHost {
		t.Errorf("%d requests at once to one host, want at most %d", got, maxPerHost)
	}
	view()
	if got := host.requests.Load(); got != 11 {
		t.Errorf("warm view made %d more requests", got-11)
	}

	u := urls["cha"]
	rec, _ := h.get(u, "", nil)
	if w, ht := edge(t, rec.Body.Bytes()); w != 40 || ht != 20 {
		t.Errorf("default size is %dx%d, want the 40x20 original, not enlarged", w, ht)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private, max-age=") || cc == "private, max-age=0" {
		t.Errorf("Cache-Control %q", cc)
	}
	again, _ := h.get(u, "", http.Header{"If-None-Match": {rec.Header().Get("ETag")}})
	if again.Code != http.StatusNotModified {
		t.Errorf("revalidation answered %d, want 304", again.Code)
	}
	h.candidates.set("big", playlistLogo(host.URL+"/l/big.png"))
	small, err := h.get(h.urlOf("big"), "60", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w, ht := edge(t, small.Body.Bytes()); w != 64 || ht != 32 {
		t.Errorf("w=60 gave %dx%d, want the 64 variant, 64x32", w, ht)
	}
}

// What a provider gets wrong is refused, remembered and passed over: the
// next request does not go back to it, the next list read offers the guide's
// icon instead, and the log says why without saying where.
func TestLogosThatCannotBeHad(t *testing.T) {
	icon := pngOf(t, 32, 32)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10"/></svg>`)
	var huge bytes.Buffer
	_ = png.Encode(&huge, image.NewGray(image.Rect(0, 0, 6000, 6000)))
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		address string // overrides the logo host's address
		policy  livetv.AddressPolicy
		code    string
	}{
		{name: "missing", handler: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, code: codeNotFound},
		{name: "denied", handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }, code: codeDenied},
		{name: "too large", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, MaxLogoBytes+1)) }, code: codeTooLarge},
		{name: "not an image", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("<html>sign in</html>"))
		}, code: codeNotImage},
		{name: "svg", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(svg) }, code: codeNotImage},
		{name: "too many pixels", handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(huge.Bytes()) }, code: codeTooBig},
		{name: "metadata address", address: "http://169.254.169.254/logo.png", policy: livetv.AddressPolicy{AllowPrivate: true}, code: codeBlocked},
		{name: "private address", address: "http://10.20.30.40/logo.png", code: codeBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.request = Request{Policy: tc.policy}
			handler := tc.handler
			if handler == nil {
				handler = func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }
			}
			host := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/icon.png" {
					_, _ = w.Write(icon)
					return
				}
				handler(w, r)
			})
			address := host.URL + "/acct-name/logo.png"
			if tc.address != "" {
				address = tc.address
			}
			guide := Candidate{Address: livetv.NewSecret(host.URL + "/icon.png"), Origin: OriginGuide, SourceID: "guide"}
			h.candidates.set("ch", playlistLogo(address), guide)
			first := h.urlOf("ch")
			if _, err := h.get(first, "", nil); !errors.Is(err, ErrNotFound) {
				t.Fatalf("first request: %v, want not found", err)
			}
			before := host.requests.Load()
			if _, err := h.get(first, "", nil); !errors.Is(err, ErrNotFound) || host.requests.Load() != before {
				t.Errorf("second request: %v after %d more requests; a failed logo is not asked for again", err, host.requests.Load()-before)
			}
			second := h.urlOf("ch")
			if second == first {
				t.Fatal("the list read offers the failed logo again")
			}
			if rec, err := h.get(second, "", nil); err != nil || rec.Code != http.StatusOK {
				t.Errorf("the guide icon: %v", err)
			}
			logs := h.logs.String()
			if !strings.Contains(logs, "reason="+tc.code) {
				t.Errorf("log %q does not give reason %s", logs, tc.code)
			}
			for _, secret := range []string{host.Listener.Addr().String(), "acct-name", "169.254", "10.20.30.40"} {
				if strings.Contains(logs, secret) {
					t.Errorf("log names %q: %s", secret, logs)
				}
			}
		})
	}
}

// A source's headers are for the host its administrator entered them for.
// A logo on another host gets the source's User-Agent and nothing else, and
// so does one that the source's host redirects elsewhere.
func TestSourceHeadersStayOnTheSourceHost(t *testing.T) {
	h := newHarness(t)
	logo := pngOf(t, 16, 16)
	other := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(logo) })
	source := newLogoHost(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved.png" {
			http.Redirect(w, r, other.URL+"/redirected.png", http.StatusFound)
			return
		}
		_, _ = w.Write(logo)
	})
	origin, _ := url.Parse(source.URL + "/playlist")
	h.request = Request{Origin: origin, Headers: map[string]livetv.Secret{
		"X-Token": livetv.NewSecret("header-secret"), "User-Agent": livetv.NewSecret("SourcePlayer/1"),
	}}
	h.candidates.set("own", playlistLogo(source.URL+"/own.png"))
	h.candidates.set("cdn", playlistLogo(other.URL+"/cdn.png"))
	h.candidates.set("moved", playlistLogo(source.URL+"/moved.png"))
	for _, id := range []string{"own", "cdn", "moved"} {
		if _, err := h.get(h.urlOf(id), "", nil); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if got := source.headerOf("/own.png").Get("X-Token"); got != "header-secret" {
		t.Errorf("the source's own host got X-Token %q", got)
	}
	for _, path := range []string{"/cdn.png", "/redirected.png"} {
		got := other.headerOf(path)
		if got == nil {
			t.Fatalf("%s was not asked for", path)
		}
		if got.Get("X-Token") != "" || got.Get("User-Agent") != "SourcePlayer/1" {
			t.Errorf("another host got X-Token %q, User-Agent %q at %s", got.Get("X-Token"), got.Get("User-Agent"), path)
		}
	}
}

// The signature is the whole authorization, so everything but a URL this
// server signed for this channel and this logo, unexpired, while live
// channels are on, is not found, and costs the provider nothing.
func TestOnlyASignedCurrentURLIsServed(t *testing.T) {
	h := newHarness(t)
	tiny := pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tiny) })
	h.candidates.set("a", playlistLogo(host.URL+"/a.png"))
	h.candidates.set("b", playlistLogo(host.URL+"/b.png"))
	good := h.urlOf("a")
	otherChannel := strings.Replace(good, Route+"a/", Route+"b/", 1)
	tampered := good[:len(good)-2] + "xx"
	if _, err := h.get(otherChannel, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("another channel's path: %v", err)
	}
	if _, err := h.get(tampered, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a tampered signature: %v", err)
	}
	h.live.Store(false)
	h.svc.SettingsWritten(context.Background())
	if _, err := h.get(good, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("live channels off: %v", err)
	}
	h.live.Store(true)
	h.svc.SettingsWritten(context.Background())
	// What the channel names is believed for viewTTL.
	later := h.now.Load().Add(viewTTL)
	h.now.Store(&later)
	h.candidates.set("a", playlistLogo(host.URL+"/changed.png"))
	if _, err := h.get(good, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a logo the channel no longer names: %v", err)
	}
	expired := later.Add(urlWindow + urlGrace + time.Second)
	h.now.Store(&expired)
	h.candidates.set("a", playlistLogo(host.URL+"/a.png"))
	if _, err := h.get(good, "", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an expired URL: %v", err)
	}
	if n := host.requests.Load(); n != 0 {
		t.Errorf("%d requests reached the logo host", n)
	}
}

// A logo slower than the route waits is answered not ready, and is there
// for the client's next try.
func TestSlowLogoIsNotReadyThenServed(t *testing.T) {
	h := newHarness(t)
	release, tiny := make(chan struct{}), pngOf(t, 8, 8)
	host := newLogoHost(t, func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write(tiny)
	})
	h.candidates.set("slow", playlistLogo(host.URL+"/slow.png"))
	u := h.urlOf("slow")
	if _, err := h.get(u, "", nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("first: %v, want not ready", err)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, err := h.get(u, "", nil)
		if err == nil && rec.Code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never served: %v", err)
		}
		time.Sleep(50 * time.Millisecond) //nolint:forbidigo // between polls of the route, which is the observable state
	}
	if n := host.requests.Load(); n != 1 {
		t.Errorf("%d requests, want the one fetch the first request started", n)
	}
}

func TestCacheEvictsLeastRecentlyUsedAndDropsPartialLogos(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logos")
	clock := time.Unix(1_700_000_000, 0)
	now := func() time.Time { clock = clock.Add(time.Second); return clock }
	variants := func(c byte) map[int][]byte {
		return map[int][]byte{64: bytes.Repeat([]byte{c}, 100), 128: bytes.Repeat([]byte{c}, 200), 256: bytes.Repeat([]byte{c}, 300)}
	}
	digest := func(c byte) string { return strings.Repeat(string(c), digestHexLen) }
	cache, err := openDiskCacheFor(dir, 2000, now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []byte("abc") {
		if err := cache.putAt(digest(c), variants(c), time.Time{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	f, _, ok := cache.open(digest('a'), 64)
	if !ok {
		t.Fatal("a is not stored")
	}
	_ = f.Close()
	if err := cache.putAt(digest('d'), variants('d'), time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	for c, want := range map[byte]bool{'a': true, 'b': false, 'c': true, 'd': true} {
		if cache.has(digest(c)) != want {
			t.Errorf("%c stored: %v, want %v", c, !want, want)
		}
	}
	if _, err := cache.root.Stat(variantName(digest('b'), 128)); err == nil {
		t.Error("the evicted logo's files are still there")
	}
	// A write cut short leaves one variant: it is not a logo.
	_ = cache.root.MkdirAll("ee", 0o700)
	_ = cache.root.WriteFile(variantName(digest('e'), 64), make([]byte, 10), 0o600)
	_ = cache.close()
	reopened, err := openDiskCacheFor(dir, 2000, now, Sizes)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.close() }()
	if logos, size := reopened.stats(); logos != 3 || size != 1800 {
		t.Errorf("reopened with %d logos, %d bytes; want 3 and 1800", logos, size)
	}
	if _, err := reopened.root.Stat(variantName(digest('e'), 64)); err == nil {
		t.Error("a partial logo is kept")
	}
}

func TestServiceStartFallsBackWhenPrimaryDirCannotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory mode permissions")
	}
	roParent := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(roParent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roParent, 0o700) })

	for _, tc := range []struct {
		name string
		kind Kind
	}{
		{"tv-channel-logos", LogoKind},
		{"tv-program-images", ProgramImageKind},
	} {
		t.Run(tc.name+"/restart_and_concurrent_close", func(t *testing.T) {
			primary := filepath.Join(roParent, tc.name)
			fallbackParent := t.TempDir()

			var logs bytes.Buffer
			svc := New(Config{
				Kind:           tc.kind,
				Dir:            primary,
				FallbackParent: func() string { return fallbackParent },
				Secret:         "secret",
				Log:            slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if err := svc.Start(t.Context()); err != nil {
				t.Fatalf("first Start failed: %v", err)
			}
			if svc.cfg.Dir != primary {
				t.Errorf("cfg.Dir was mutated to %q, want %q", svc.cfg.Dir, primary)
			}
			firstDir := svc.cache.Load().dir
			if filepath.Dir(firstDir) != fallbackParent || !strings.HasPrefix(filepath.Base(firstDir), tc.name+"-") {
				t.Errorf("first active dir = %q, want fresh directory under %q", firstDir, fallbackParent)
			}
			if _, err := os.Stat(firstDir); err != nil {
				t.Errorf("first fallback dir was not created: %v", err)
			}

			// Concurrent Close calls must be race-free and remove the fallback dir once.
			startClose := make(chan struct{})
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					<-startClose
					if err := svc.Close(); err != nil {
						t.Errorf("concurrent Close failed: %v", err)
					}
				})
			}
			close(startClose)
			wg.Wait()
			if _, err := os.Stat(firstDir); !os.IsNotExist(err) {
				t.Errorf("first ephemeral fallback dir %q was not removed on Close", firstDir)
			}

			// Second Start must keep using the immutable primary (triggering a fresh
			// ephemeral fallback) and remove it cleanly on the second Close.
			if err := svc.Start(t.Context()); err != nil {
				t.Fatalf("second Start failed: %v", err)
			}
			secondDir := svc.cache.Load().dir
			if secondDir == firstDir {
				t.Errorf("second Start reused first ephemeral dir %q", firstDir)
			}
			if err := svc.Close(); err != nil {
				t.Fatalf("second Close failed: %v", err)
			}
			if list, err := os.ReadDir(fallbackParent); err != nil || len(list) != 0 {
				t.Errorf("fallback parent %q not empty after second Close: %v (err=%v)", fallbackParent, list, err)
			}
		})
	}

	// When both primary and fallback parent cannot be opened, Start returns an
	// error naming both attempts.
	primary := filepath.Join(roParent, "tv-channel-logos")
	var logs bytes.Buffer
	failing := New(Config{
		Dir:            primary,
		FallbackParent: func() string { return roParent },
		Secret:         "secret",
		Log:            slog.New(slog.NewTextHandler(&logs, nil)),
	})
	err := failing.Start(t.Context())
	if err == nil {
		_ = failing.Close()
		t.Fatal("Start succeeded when both primary and fallback parent were unwritable")
	}
	if !strings.Contains(err.Error(), primary) || !strings.Contains(err.Error(), roParent) {
		t.Errorf("error should report both primary and fallback parent paths: %v", err)
	}
}
