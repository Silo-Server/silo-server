package scanbench

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEnsureLiveAuthRequiresExplicitPassword(t *testing.T) {
	setupPassword := make(chan string, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/system/setup", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"needs_setup": true}`)
	})
	mux.HandleFunc("POST /api/v2/auth/setup", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Password string `json:"password"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		setupPassword <- req.Password
		_, _ = fmt.Fprint(w, `{"access_token": "setup-token"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := newLiveAPIClient(server.URL)
	cfg := DefaultLiveConfig()
	if err := ensureLiveAuth(t.Context(), client, cfg.Username, cfg.Password); err == nil {
		t.Fatal("initial setup accepted the default config without an explicit password")
	}
	select {
	case <-setupPassword:
		t.Fatal("initial setup request was sent without an explicit password")
	default:
	}
	const supplied = "explicit-test-password"
	if err := ensureLiveAuth(t.Context(), client, cfg.Username, supplied); err != nil {
		t.Fatal(err)
	}
	select {
	case password := <-setupPassword:
		if password != supplied || client.token != "setup-token" {
			t.Fatal("initial setup did not use the supplied password or save the returned token")
		}
	default:
		t.Fatal("expected an initial setup request")
	}
}

func TestSetupLiveLibrariesReturnsScanRejection(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/libraries", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"items": [{"id": "movies"}]}`)
	})
	mux.HandleFunc("POST /api/v2/scan", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "scan rejected", http.StatusConflict)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	ids, err := setupLiveLibraries(t.Context(), LiveConfig{SkipCreate: true}, newLiveAPIClient(server.URL))
	if err == nil || !strings.Contains(err.Error(), "library movies") || !strings.Contains(err.Error(), "HTTP 409") || len(ids) != 0 {
		t.Fatalf("got IDs %v and error %v, want scan rejection for movies", ids, err)
	}
}

func TestLiveProfilerWaitsForScheduledCaptures(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/profile", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "cpu profile fixture")
	})
	mux.HandleFunc("GET /debug/pprof/heap", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "heap profile fixture")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	profiles := newLiveProfiler(server.URL, dir)
	profiles.schedule(t.Context(), t.Context(), "scan", time.Millisecond)
	profiles.schedule(t.Context(), t.Context(), "artwork", time.Millisecond)
	got := profiles.wait()
	want := []string{
		filepath.Join(dir, "cpu-artwork.pb.gz"), filepath.Join(dir, "cpu-scan.pb.gz"),
		filepath.Join(dir, "heap-artwork.pb.gz"), filepath.Join(dir, "heap-scan.pb.gz"),
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("captured profiles %v, want %v", got, want)
	}
}

func TestLiveProfilerSkipsCaptureIfPhaseEndsWhileSlotBusy(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/profile", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		_, _ = fmt.Fprint(w, "cpu profile fixture")
	})
	mux.HandleFunc("GET /debug/pprof/heap", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "heap profile fixture")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	dir := t.TempDir()
	profiles := newLiveProfiler(server.URL, dir)
	scanCtx, cancelScan := context.WithCancel(t.Context())
	defer cancelScan()
	profiles.schedule(t.Context(), scanCtx, "scan", 0)
	defer unblock()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("scan profile request did not start")
	}

	// Artwork phase starts and finishes while scan still holds the pprof slot.
	artCtx, cancelArt := context.WithCancel(t.Context())
	profiles.schedule(t.Context(), artCtx, "artwork", 0)
	cancelArt()
	unblock()

	got := profiles.wait()
	want := []string{
		filepath.Join(dir, "cpu-scan.pb.gz"),
		filepath.Join(dir, "heap-scan.pb.gz"),
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("captured profiles %v, want only scan profiles %v", got, want)
	}
}

func TestLiveProfilerCancelsActivePhase(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/debug/pprof/profile" {
			t.Error("unexpected heap request after phase ended")
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
		_, _ = fmt.Fprint(w, "incomplete")
	}))
	defer server.Close()
	defer close(release)
	profiles := newLiveProfiler(server.URL, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	profiles.schedule(t.Context(), ctx, "scan", 0)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("profile request did not start")
	}
	cancel()
	done := make(chan []string, 1)
	go func() { done <- profiles.wait() }()
	select {
	case got := <-done:
		if len(got) != 0 {
			t.Fatalf("reported interrupted capture %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("active capture outlived the scan")
	}
}

func TestLiveAPIDestination(t *testing.T) {
	for _, addr := range []string{"https://media.example", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if err := validateLiveAPIURL(addr); err != nil {
			t.Errorf("rejected %s: %v", addr, err)
		}
	}
	if err := validateLiveAPIURL("http://media.example"); err == nil {
		t.Fatal("accepted remote HTTP")
	}
	client := newLiveAPIClient("https://media.example")
	initial, err := http.NewRequestWithContext(t.Context(), http.MethodPost, client.baseURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for addr, allowed := range map[string]bool{
		"https://media.example/setup": true,
		"https://alt.media.example":   false,
		"http://media.example":        false,
		"https://media.example:8443":  false,
	} {
		next, err := http.NewRequestWithContext(t.Context(), http.MethodPost, addr, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := client.http.CheckRedirect(next, []*http.Request{initial}); (err == nil) != allowed {
			t.Errorf("redirect to %s: allowed=%v, got %v", addr, allowed, err)
		}
	}
}

func TestLivePhaseExcludesGaugeCPU(t *testing.T) {
	dir := t.TempDir()
	setCPU := func(usage string) {
		if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec "+usage+"\n"), 0o600); err != nil {
			t.Error(err)
		}
	}
	setCPU("0")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		setCPU("1000000")
		_, _ = fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	client := newLiveAPIClient(server.URL)
	client.token = "fixture"
	sampler := &liveSampler{client: client, cgDir: dir}
	start := sampler.startPhase()
	setCPU("1250000")
	end := sampler.endPhase()
	got := buildLivePhase(sampler, start, end, promMetricsSnapshot{}, promMetricsSnapshot{}, nil, nil)
	if got.CPUSec != 0.25 {
		t.Fatalf("phase CPU = %v, want 0.25 seconds", got.CPUSec)
	}
}

type captureQueryDB struct {
	sqls []string
}

func (d *captureQueryDB) queryLines(_ context.Context, sql string) ([]string, error) {
	d.sqls = append(d.sqls, sql)
	if strings.Contains(sql, "SELECT count(*)") {
		return []string{"0"}, nil
	}
	return nil, nil
}

func (*captureQueryDB) close(context.Context) {}

func TestWaitPeopleDrainedMatchesActiveOrEligibleWorkOnly(t *testing.T) {
	db := &captureQueryDB{}
	if err := waitPeopleDrained(t.Context(), db, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if len(db.sqls) != 2 {
		t.Fatalf("got %d queries, want 2 (due-retries scan + active/eligible count)", len(db.sqls))
	}
	countSQL := db.sqls[1]
	for _, want := range []string{
		"metadata_refresh_outcome IS NULL AND metadata_refresh_due_at IS NOT NULL",
		"metadata_refresh_outcome IN ('answered', 'not_found')",
		"metadata_refresh_attempted_at IS NULL",
		"metadata_refresh_due_at <= NOW()",
		"metadata_refresh_attempted_at <= NOW() - make_interval(secs => 604800)",
		"COALESCE(tmdb_id, '') <> ''",
		"COALESCE(imdb_id, '') <> ''",
		"COALESCE(tvdb_id, '') <> ''",
	} {
		if !strings.Contains(countSQL, want) {
			t.Fatalf("query %q missing %q", countSQL, want)
		}
	}
}

type retryDrainDB struct {
	polls int
}

func (d *retryDrainDB) queryLines(_ context.Context, sql string) ([]string, error) {
	switch {
	case strings.Contains(sql, "SELECT id, COALESCE(metadata_refresh_outcome, ''), COALESCE(metadata_refresh_failures, 0)\n"):
		// Poll 1: person 42 is a due retry with prior outcome 'failed' (failures=1).
		if d.polls == 0 {
			return []string{"42\tfailed\t1"}, nil
		}
		return nil, nil
	case strings.Contains(sql, "WHERE id IN (42)"):
		// Poll 1: still due; Poll 2: claimed in-flight (due_at = now + 3600, same outcome/failures);
		// Poll 3: finished with outcome 'answered' and 90-day due_at.
		switch d.polls {
		case 0:
			return []string{"42\tfailed\t1\t1000\t1000"}, nil
		case 1:
			return []string{"42\tfailed\t1\t4600\t1000"}, nil
		default:
			return []string{"42\tanswered\t0\t7777000\t1000"}, nil
		}
	case strings.Contains(sql, "SELECT count(*)"):
		d.polls++
		if d.polls == 1 {
			return []string{"1"}, nil
		}
		return []string{"0"}, nil
	default:
		return nil, nil
	}
}

func (*retryDrainDB) close(context.Context) {}

func TestWaitPeopleDrainedWaitsForInFlightRetryWithPriorOutcome(t *testing.T) {
	db := &retryDrainDB{}
	if err := waitPeopleDrained(t.Context(), db, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if db.polls != 3 {
		t.Fatalf("drained after %d polls, want 3 (due -> claimed in-flight -> settled)", db.polls)
	}
}

func TestPruneSettledPeopleRetriesBatchesLargeIDLists(t *testing.T) {
	watched := make(map[int64]personRetryBaseline, peopleRetryBatchSize+25)
	for i := int64(1); i <= peopleRetryBatchSize+25; i++ {
		watched[i] = personRetryBaseline{outcome: "failed", failures: 1}
	}
	db := &captureQueryDB{}
	if err := pruneSettledPeopleRetries(t.Context(), db, watched, 3660); err != nil {
		t.Fatal(err)
	}
	if len(db.sqls) != 2 {
		t.Fatalf("got %d batched queries, want 2 for %d IDs", len(db.sqls), peopleRetryBatchSize+25)
	}
	if len(watched) != 0 {
		t.Fatalf("unseen IDs remaining = %d, want 0", len(watched))
	}
}

type peopleSampleDB struct {
	captureQueryDB
}

func (db *peopleSampleDB) queryLines(_ context.Context, sql string) ([]string, error) {
	db.sqls = append(db.sqls, sql)
	// Two database observations two minutes apart, regardless of how
	// little time the local resource sampler spends between its readings.
	if len(db.sqls) == 1 {
		return []string{"20\t10\t8\t1\t60000000"}, nil
	}
	return []string{"20\t14\t11\t2\t180000000"}, nil
}

func TestLivePeopleRateUsesCountObservationWindow(t *testing.T) {
	db := &peopleSampleDB{}
	report := &LiveReport{}
	if err := runLivePeoplePhase(t.Context(), LiveConfig{}, db, &liveSampler{}, report); err != nil {
		t.Fatal(err)
	}
	got := report.People
	if got.ObservedPerMin != 2 || got.EstimatedBacklogMin != 3 || got.DeferredNullOutcome != 2 || got.AnsweredAfter != 11 {
		t.Fatalf("got %+v, want 4 attempts in 2 minutes with 6 remaining", got)
	}
	if len(db.sqls) != 2 {
		t.Fatalf("got %d queries, want one per observation", len(db.sqls))
	}
	deferredSQL := db.sqls[1]
	for _, want := range []string{
		"metadata_refresh_attempted_at IS NOT NULL",
		"metadata_refresh_outcome IS NULL",
		"metadata_refresh_due_at IS NULL",
		"metadata_refresh_attempted_at > NOW() - make_interval(secs => 604800)",
	} {
		if !strings.Contains(deferredSQL, want) {
			t.Fatalf("deferred query %q missing %q", deferredSQL, want)
		}
	}
}

func TestManifestFilePathUsesTheLibraryRoot(t *testing.T) {
	for _, tc := range []struct{ path, folder, file string }{
		{"/tv/Show/Season 01/Show.S01E01.mkv", "Show", "Season 01/Show.S01E01.mkv"},
		{"/tv/Show/Show.S01E02.mkv", "Show", "Show.S01E02.mkv"},
		{"/movies/Film/Other/Disc 1/Other.mkv", "Other", "Disc 1/Other.mkv"},
		{"/movies/Filmography/Title.mkv", "Filmography", "Title.mkv"},
		{"/tv/Loose.mkv", "", "/tv/Loose.mkv"},
	} {
		folder, file := manifestFilePath(tc.path, []string{"/movies/Film", "/media/../tv/", "/./movies"})
		if folder != tc.folder || file != tc.file {
			t.Errorf("path %q mapped to %q / %q", tc.path, folder, file)
		}
	}
}

func TestLiveSamplerSummarizesExplicitBoundarySamples(t *testing.T) {
	start := time.Now()
	const mib = 1024 * 1024
	begin := liveSample{t: start, cpuUSec: 2_000_000, netRX: 3 * mib, siloRSS: 100 * mib, groupCPUSec: map[string]float64{"api": 2}}
	mid := liveSample{t: start.Add(500 * time.Millisecond), cpuUSec: 4_000_000, netRX: 5 * mib, siloRSS: 250 * mib, groupCPUSec: map[string]float64{"api": 3}}
	end := liveSample{t: start.Add(time.Second), cpuUSec: 6_000_000, netRX: 8 * mib, siloRSS: 150 * mib, groupCPUSec: map[string]float64{"api": 5}}
	sampler := &liveSampler{samples: []liveSample{end, mid, begin}}
	// Pass endpoints out of order too to confirm chronological normalization
	// and retention of explicit boundary samples regardless of API latency.
	cpu, _, _, peakRSS, _, rx, group := sampler.summarize(end, begin)
	if cpu != 4 || rx != 5 || peakRSS != 250 || group["api"] != 3 {
		t.Fatalf("got CPU %.1fs, network %.1f MiB, peakRSS %.0f MiB, group CPU %v; want 4, 5, 250, api:3", cpu, rx, peakRSS, group)
	}
}

type accuracyTestDB struct {
	catalog []string
}

func (d accuracyTestDB) queryLines(_ context.Context, sql string) ([]string, error) {
	if strings.Contains(sql, "FROM media_folder_paths") {
		return []string{`{"library":"1","path":"/movies"}`, `{"library":"1","path":"/media/movies"}`, `{"library":"2","path":"/tv"}`}, nil
	}
	if strings.Contains(sql, "FROM media_files") {
		return d.catalog, nil
	}
	return nil, nil
}

func (accuracyTestDB) close(context.Context) {}

func TestLiveAccuracyCountsMissingManifestFolders(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "titles.json")
	const data = `{"movies": [{"id": 1, "folder": "First Film","files":{"Disc 1/First Film.mkv":{}}}, {"id": 2, "folder": "Second Film"}],
		"series": [{"id": 3, "folder": "First Show"}]}`
	if err := os.WriteFile(manifest, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	db := accuracyTestDB{catalog: []string{
		`{"library":"1","path":"/media/movies/First Film/Disc 1/First Film.mkv","id":"1","kind":"movie","status":"matched"}`,
		`{"library":"1","path":"/media/movies/Other Film/Other Film.mkv","id":"4","kind":"movie","status":"matched"}`,
	}}
	report, err := scoreLiveAccuracy(t.Context(), db, manifest, []string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	if m := report.Movies; m == nil || m.Total != 2 || m.Correct != 1 || m.Unmatched != 1 || m.CorrectPct != 50 || m.MissingFolders != 1 || m.UnexpectedMatches != 1 {
		t.Fatalf("movies accuracy %+v, want one correct and one missing from two expected folders", m)
	}
	if s := report.Series; s == nil || s.Total != 1 || s.Unmatched != 1 || s.CorrectPct != 0 {
		t.Fatalf("series accuracy %+v, want one missing folder and 0%% accuracy", s)
	}
}

func TestLiveAccuracyChecksEveryFileInScannedLibraries(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "titles.json")
	const data = `{
 "movies":[{"id":1,"folder":"Film"},{"id":2,"folder":"Second","files":{"A.mkv":{},"B.mkv":{}}}],
 "series":[{"id":3,"folder":"Show","files":{"Show.S01E01.mkv":{"season":1,"episode":1},"Show.S01E02.mkv":{"season":1,"episode":2}}}]
 }`
	if err := os.WriteFile(manifest, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	db := accuracyTestDB{catalog: []string{
		`{"library":"1","kind":"movie","path":"/movies/Film/A.mkv","id":"9","status":"matched"}`,
		`{"library":"1","kind":"movie","path":"/movies/Film/B.mkv","id":"1","status":"matched"}`,
		`{"library":"1","kind":"movie","path":"/movies/Second/A.mkv","id":"2","status":"matched"}`,
		`{"library":"4","kind":"movie","path":"/other/Second/B.mkv","id":"2","status":"matched"}`,
		`{"library":"2","kind":"series","path":"/tv/Show/Show.S01E01.mkv","id":"3","status":"matched","season":1,"episode":2}`,
		`{"library":"2","kind":"series","path":"/tv/Show/Show.S01E02.mkv","id":"3","status":"matched","season":1,"episode":1}`,
	}}
	for range 2 {
		report, err := scoreLiveAccuracy(t.Context(), db, manifest, []string{"1", "2"})
		if err != nil {
			t.Fatal(err)
		}
		if m := report.Movies; m.Wrong != 1 || m.Unmatched != 1 || m.MissingFiles != 1 || m.Correct != 0 {
			t.Fatalf("movies %+v, want wrong version and missing variant", m)
		}
		if s := report.Series; s.Wrong != 1 || s.WrongEpisodes != 2 || s.Correct != 0 {
			t.Fatalf("series %+v, want swapped episodes", s)
		}
		slices.Reverse(db.catalog)
	}
}
