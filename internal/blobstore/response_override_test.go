package blobstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

const (
	overrideTestBucket = "artwork"
	overrideTestHex64  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	overrideMonthKey    = "tmdb/movies/550/poster/w500." + overrideTestHex64 + ".webp"
	overrideWeekKey     = "chapter-images/7/3-" + overrideTestHex64 + "/w320.webp"
	overrideCollageKey  = "collection-images/c1/collage/original.0123456789abcdef.webp"
	overrideUnservedKey = "backups/x/movies/1/poster/original." + overrideTestHex64 + ".webp"
)

// overrideMode is how the fake storage answers a read link that carries
// response-cache-control (or, for modePlainHeader, the plain link).
type overrideMode int32

const (
	modeHonours      overrideMode = iota // sends the requested value as Cache-Control
	modeIgnores                          // ignores the parameter
	modeRefuses                          // answers 400 to the parameter
	modePlainHeader                      // sends a Cache-Control of its own on the plain link
	modeRewritesWeek                     // sends another value for the Week value
	modeStalls                           // never answers a link that carries the parameter
	modeUnavailable                      // answers 503 to the parameter
	modeRedirects                        // answers a redirect to the parameter
)

// overrideStorage is an httptest S3 for the check: it stores the fixture and
// answers the read links the way its mode says.
type overrideStorage struct {
	server  *httptest.Server
	mode    atomic.Int32
	release chan struct{}

	mu       sync.Mutex
	objects  map[string][]byte
	followed bool
}

func newOverrideStorage(t *testing.T, mode overrideMode) *overrideStorage {
	t.Helper()
	s := &overrideStorage{release: make(chan struct{}), objects: map[string][]byte{}}
	s.mode.Store(int32(mode))
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		close(s.release)
		s.server.Close()
	})
	return s
}

func (s *overrideStorage) client() *s3client.Client {
	return s3client.NewClient(s3client.BucketConfig{
		Endpoint: s.server.URL, Region: "us-east-1", Bucket: overrideTestBucket,
		PathStyle: true, AccessKey: "test", SecretKey: "test-secret",
	})
}

func (s *overrideStorage) objectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

func (s *overrideStorage) followedRedirect() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.followed
}

func (s *overrideStorage) serve(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/"+overrideTestBucket+"/")
	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.objects[key] = body
		s.mu.Unlock()
		w.Header().Set("ETag", `"etag"`)
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		s.get(w, r, key)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *overrideStorage) get(w http.ResponseWriter, r *http.Request, key string) {
	if key == "elsewhere" {
		s.mu.Lock()
		s.followed = true
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	body, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		return
	}
	mode := overrideMode(s.mode.Load())
	requested := r.URL.Query().Get("response-cache-control")
	if requested == "" && mode == modePlainHeader {
		w.Header().Set("Cache-Control", "max-age=60")
	}
	if requested != "" && s.answerOverride(w, r, mode, requested) {
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// answerOverride applies the mode to a link that carries response-cache-control.
// It reports true when it already answered the request.
func (s *overrideStorage) answerOverride(w http.ResponseWriter, r *http.Request, mode overrideMode, requested string) bool {
	switch mode {
	case modeIgnores:
	case modeRefuses:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "<Error><Code>InvalidArgument</Code></Error>")
		return true
	case modeRewritesWeek:
		if requested == artworkkey.CacheWeek {
			w.Header().Set("Cache-Control", "public, max-age=60")
		} else {
			w.Header().Set("Cache-Control", requested)
		}
	case modeStalls:
		select {
		case <-r.Context().Done():
		case <-s.release:
		}
		return true
	case modeUnavailable:
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	case modeRedirects:
		w.Header().Set("Location", "/"+overrideTestBucket+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		return true
	default:
		w.Header().Set("Cache-Control", requested)
	}
	return false
}

// fakeOverrideSettings is the settings dependency: one value, with failures
// and a gate a test can set.
type fakeOverrideSettings struct {
	mu      sync.Mutex
	value   string
	getErrs int           // the next getErrs reads fail
	gate    chan struct{} // when set, a read waits for it
	entered chan struct{} // when set, a read announces itself here first
	updates int
}

func (f *fakeOverrideSettings) Get(ctx context.Context, key string) (string, error) {
	if key != ResponseOverrideSettingKey {
		return "", errors.New("unexpected settings key")
	}
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErrs > 0 {
		f.getErrs--
		return "", errors.New("settings unavailable")
	}
	return f.value, nil
}

func (f *fakeOverrideSettings) UpdateValueAtomic(_ context.Context, key string, update func(string) (string, error)) error {
	if key != ResponseOverrideSettingKey {
		return errors.New("unexpected settings key")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	next, err := update(f.value)
	if err != nil {
		return err
	}
	f.value = next
	f.updates++
	return nil
}

func (f *fakeOverrideSettings) set(value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.value = value
}

func (f *fakeOverrideSettings) updateCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates
}

// recorded returns the entry the row holds for fingerprint, or "".
func (f *fakeOverrideSettings) recorded(t *testing.T, fingerprint string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.value == "" {
		return ""
	}
	var record map[string]string
	if err := json.Unmarshal([]byte(f.value), &record); err != nil {
		t.Fatalf("the recorded value is not a JSON object of strings: %v", err)
	}
	return record[fingerprint]
}

func overrideTestClient() *s3client.Client {
	return s3client.NewClient(s3client.BucketConfig{
		Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: overrideTestBucket,
		PathStyle: true, AccessKey: "test", SecretKey: "test-secret",
	})
}

// The check records `pass` only for storage that honors both override values,
// `fail` for storage that refuses, ignores or rewrites them, and nothing when
// the evidence is inconclusive. Every link comes from the production SigV4 path
// of a working client.
func TestResponseOverrideCheckClassifiesStorage(t *testing.T) {
	cases := []struct {
		name    string
		mode    overrideMode
		want    string        // the recorded entry; "" means nothing is published
		timeout time.Duration // a shorter check deadline for the stall
	}{
		{"a_honours", modeHonours, overridePass, 0}, //nolint:misspell // keeps its original case name
		{"b_ignores", modeIgnores, overrideFail, 0},
		{"c_refuses_400", modeRefuses, overrideFail, 0},
		{"d_plain_has_header", modePlainHeader, overrideFail, 0},
		{"e_rewrites_week", modeRewritesWeek, overrideFail, 0},
		// The stalled link outlasts the deadline, so the case waits for it: the
		// loopback server cannot run under a synctest clock.
		{"f_stalls", modeStalls, "", 300 * time.Millisecond},
		{"g_503", modeUnavailable, "", 0},
		{"h_redirects", modeRedirects, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storage := newOverrideStorage(t, tc.mode)
			client := storage.client()
			settings := &fakeOverrideSettings{}
			o := newResponseOverride(client, settings, nil)
			if tc.timeout > 0 {
				o.checkTimeout = tc.timeout
			}

			finished := o.attempt(t.Context())

			if finished != (tc.want != "") {
				t.Errorf("attempt finished = %v, want %v", finished, tc.want != "")
			}
			if got := settings.recorded(t, o.fingerprint); got != tc.want {
				t.Errorf("recorded entry = %q, want %q", got, tc.want)
			}
			if tc.want == "" && settings.updateCount() != 0 {
				t.Error("an inconclusive check published a result")
			}
			if got, want := client.ResponseOverride(), tc.want == overridePass; got != want {
				t.Errorf("override flag = %v, want %v", got, want)
			}
			if n := storage.objectCount(); n != 0 {
				t.Errorf("%d fixture objects left in storage", n)
			}
			if storage.followedRedirect() {
				t.Error("the check followed a redirect")
			}
		})
	}
}

func TestResponseOverrideFingerprintSeparatesSettings(t *testing.T) {
	base := s3client.BucketConfig{
		Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "artwork", KeyPrefix: "silo",
		PathStyle: true, AccessKey: "AKIA1", SecretKey: "secret-1",
	}
	fingerprint := func(version int, edit func(*s3client.BucketConfig)) string {
		cfg := base
		if edit != nil {
			edit(&cfg)
		}
		return responseOverrideFingerprintFor(s3client.NewClient(cfg), version)
	}
	want := fingerprint(responseOverrideProbeVersion, nil)

	for name, edit := range map[string]func(*s3client.BucketConfig){
		"endpoint":      func(c *s3client.BucketConfig) { c.Endpoint = "https://other.example.test" },
		"bucket":        func(c *s3client.BucketConfig) { c.Bucket = "other" },
		"prefix":        func(c *s3client.BucketConfig) { c.KeyPrefix = "other" },
		"prefix case":   func(c *s3client.BucketConfig) { c.KeyPrefix = "SILO" },
		"region":        func(c *s3client.BucketConfig) { c.Region = "eu-west-1" },
		"path style":    func(c *s3client.BucketConfig) { c.PathStyle = false },
		"access key id": func(c *s3client.BucketConfig) { c.AccessKey = "AKIA2" },
		// KeyPrefix() of the first is " silo": a second normalization would turn
		// it into "silo", the prefix of the base, and merge the two.
		"leading space kept": func(c *s3client.BucketConfig) { c.KeyPrefix = "/ silo" },
	} {
		if got := fingerprint(responseOverrideProbeVersion, edit); got == want {
			t.Errorf("a change of %s kept the fingerprint", name)
		}
	}
	if got := fingerprint(responseOverrideProbeVersion+1, nil); got == want {
		t.Error("a new probe version kept the fingerprint")
	}

	for name, edit := range map[string]func(*s3client.BucketConfig){
		"secret key":        func(c *s3client.BucketConfig) { c.SecretKey = "secret-2" },
		"endpoint spelling": func(c *s3client.BucketConfig) { c.Endpoint = " https://S3.Example.test " },
		"bucket case":       func(c *s3client.BucketConfig) { c.Bucket = "Artwork" },
		"default region":    func(c *s3client.BucketConfig) { c.Region = "" },
	} {
		if got := fingerprint(responseOverrideProbeVersion, edit); got != want {
			t.Errorf("a change of %s moved the fingerprint", name)
		}
	}
}

func overrideLinkValue(t *testing.T, store *S3, key string) (string, string) {
	t.Helper()
	raw, _, err := store.DirectURL(t.Context(), key, time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Query().Get("response-cache-control"), raw
}

func TestResponseOverrideSignsOnlyAfterPass(t *testing.T) {
	storage := newOverrideStorage(t, modeHonours)
	client := storage.client()
	store := NewS3(client)
	keys := []struct{ name, key, want string }{
		{"Month key", overrideMonthKey, artworkkey.CacheMonth},
		{"Week key", overrideWeekKey, artworkkey.CacheWeek},
		{"collage key", overrideCollageKey, ""},
		{"unserved Month-shaped key", overrideUnservedKey, ""},
	}
	for _, k := range keys {
		if got, _ := overrideLinkValue(t, store, k.key); got != "" {
			t.Errorf("%s signed %q before the check passed", k.name, got)
		}
	}

	o := newResponseOverride(client, &fakeOverrideSettings{}, nil)
	if !o.attempt(t.Context()) || !client.ResponseOverride() {
		t.Fatal("the check against honoring storage did not turn the override on")
	}
	for _, k := range keys {
		if got, _ := overrideLinkValue(t, store, k.key); got != k.want {
			t.Errorf("%s signed %q after the check passed, want %q", k.name, got, k.want)
		}
	}

	// A public or token link has no SigV4 signature the parameter could join.
	for name, auth := range map[string]string{"token": s3client.URLAuthCloudflareToken, "public": s3client.URLAuthPublic} {
		cdn := s3client.NewClient(s3client.BucketConfig{
			Endpoint: "https://s3.example.test", PublicEndpoint: "https://cdn.example.test", Region: "us-east-1",
			Bucket: overrideTestBucket, PathStyle: true, AccessKey: "test", SecretKey: "test-secret",
			URLAuth: auth, TokenSecret: "token-secret",
		})
		for _, on := range []bool{false, true} {
			cdn.SetResponseOverride(on)
			if _, raw := overrideLinkValue(t, NewS3(cdn), overrideMonthKey); strings.Contains(raw, "response-cache-control") {
				t.Errorf("%s link with the flag %v carries the override: %s", name, on, raw)
			}
		}
	}
}

func TestResponseOverrideStartsOffAndDoesNotBlock(t *testing.T) {
	storage := newOverrideStorage(t, modeHonours)
	client := storage.client()
	client.SetResponseOverride(true)
	settings := &fakeOverrideSettings{gate: make(chan struct{}), entered: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	StartResponseOverride(ctx, client, settings, nil)

	if client.ResponseOverride() {
		t.Fatal("the override is on after start")
	}
	select {
	case <-settings.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never read the row")
	}
	// The read is still blocked on its gate: start returned without it.
	if client.ResponseOverride() {
		t.Fatal("the override turned on before the read returned")
	}
}

func TestResponseOverrideRetriesAfterSettingsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := &fakeOverrideSettings{getErrs: 1}
		var checks atomic.Int32
		o := newResponseOverride(overrideTestClient(), settings, nil)
		o.check = func(context.Context) checkResult {
			checks.Add(1)
			return checkResult{outcome: overridePass}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.run(ctx)
		}()

		synctest.Wait()
		if n := checks.Load(); n != 0 {
			t.Fatalf("%d storage checks ran after a failed settings read", n)
		}
		if o.client.ResponseOverride() {
			t.Fatal("the override is on after a failed read")
		}

		time.Sleep(responseOverrideRetryInterval) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		synctest.Wait()

		if n := checks.Load(); n != 1 {
			t.Fatalf("checks after the retry = %d, want 1", n)
		}
		if got := settings.recorded(t, o.fingerprint); got != overridePass {
			t.Fatalf("recorded entry = %q, want pass", got)
		}
		if !o.client.ResponseOverride() {
			t.Fatal("the override is off after a published pass")
		}
		<-done
	})
}

func TestResponseOverrideRetryAdoptsPublishedEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := &fakeOverrideSettings{}
		var checks atomic.Int32
		o := newResponseOverride(overrideTestClient(), settings, nil)
		o.check = func(context.Context) checkResult {
			checks.Add(1)
			return checkResult{reason: "network"} // inconclusive
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.run(ctx)
		}()

		synctest.Wait()
		if n := checks.Load(); n != 1 {
			t.Fatalf("checks before the retry = %d, want 1", n)
		}
		if settings.updateCount() != 0 || o.client.ResponseOverride() {
			t.Fatal("an inconclusive check published a result or turned the override on")
		}

		// Another replica finishes its check and publishes.
		settings.set(`{"` + o.fingerprint + `":"pass"}`)
		time.Sleep(responseOverrideRetryInterval) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		synctest.Wait()

		if n := checks.Load(); n != 1 {
			t.Fatalf("checks after the retry = %d, want 1 (the entry is adopted without a storage request)", n)
		}
		if !o.client.ResponseOverride() {
			t.Fatal("the override did not follow the published pass")
		}
		<-done
	})
}

func TestResponseOverrideRetryStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := &fakeOverrideSettings{}
		var checks atomic.Int32
		o := newResponseOverride(overrideTestClient(), settings, nil)
		o.check = func(context.Context) checkResult {
			checks.Add(1)
			return checkResult{reason: "network"} // inconclusive
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.run(ctx)
		}()

		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the worker is still running after its context ended")
		}

		time.Sleep(2 * responseOverrideRetryInterval) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
		synctest.Wait()
		if n := checks.Load(); n != 1 {
			t.Fatalf("checks = %d, want 1: a canceled worker retried", n)
		}
	})
}

func TestResponseOverrideWithoutSettingsStaysOff(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	client := s3client.NewClient(s3client.BucketConfig{
		Endpoint: server.URL, Region: "us-east-1", Bucket: overrideTestBucket,
		PathStyle: true, AccessKey: "test", SecretKey: "test-secret",
	})
	client.SetResponseOverride(true)

	synctest.Test(t, func(t *testing.T) {
		StartResponseOverride(t.Context(), client, nil, nil)
		synctest.Wait()
	})

	if client.ResponseOverride() {
		t.Fatal("the override is on with no settings dependency")
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d storage requests with no settings dependency", n)
	}
}

// Two replicas whose own checks fail for different reasons: the one that adds
// the entry logs it as published with its reason, and the other, which finds
// the entry already there with the same outcome, logs it as adopted with no
// reason, since its own result is not the one stored.
func TestResponseOverrideSameOutcomeLoserLogsAdopted(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	ctx := t.Context()
	client := overrideTestClient()
	settings := &fakeOverrideSettings{}
	first := newResponseOverride(client, settings, nil)
	second := newResponseOverride(client, settings, nil)
	for _, worker := range []*responseOverride{first, second} {
		if entry, err := worker.readRecorded(ctx); err != nil || entry != "" {
			t.Fatalf("setup: readRecorded = %q, %v; want no entry", entry, err)
		}
	}

	if err := first.settle(ctx, overrideFail, "reason", "header"); err != nil {
		t.Fatal(err)
	}
	published := logs.String()
	if !strings.Contains(published, "source=published") || !strings.Contains(published, "reason=header") {
		t.Fatalf("the replica that added the entry logged %q, want source=published with its reason", published)
	}

	logs.Reset()
	if err := second.settle(ctx, overrideFail, "reason", "status", "status", 400); err != nil {
		t.Fatal(err)
	}
	adopted := logs.String()
	if !strings.Contains(adopted, "source=adopted") || strings.Contains(adopted, "reason=") || strings.Contains(adopted, "status=") {
		t.Fatalf("the replica that found the entry logged %q, want source=adopted with no reason", adopted)
	}
}
