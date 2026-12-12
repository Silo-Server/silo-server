package scanbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompareLiveRequiresSameWorkloadWithoutManifest(t *testing.T) {
	makeReport := func(root string, size int, extra ...string) *Report {
		t.Helper()
		db := accuracyTestDB{catalog: []string{
			fmt.Sprintf(`{"id":1,"library":"1","path":"%s/Film/A.mkv","kind":"movie","size":%d}`, root, size),
		}}
		db.catalog = append(db.catalog, extra...)
		workload, err := collectLiveWorkload(t.Context(), db, LiveConfig{}, []string{"1"})
		if err != nil {
			t.Fatal(err)
		}
		return &Report{Kind: ReportKindLive, Live: &LiveReport{Workload: workload, ScanSummary: LiveScanSummary{MediaFiles: 1}}}
	}
	base := makeReport("/movies", 12)
	candidate := makeReport("/media/movies", 12)
	candidate.Live.ScanSummary.MediaFiles = 10
	candidate.Live.ScanSummary.EpFilesTotal = 9
	if _, err := CompareReports(base, candidate); err != nil {
		t.Fatalf("same fixture under a different mount alongside unrelated libraries: %v", err)
	}
	missing := makeReport("/movies", 12)
	missing.Live.Workload.FilesSHA256 = ""
	extra := makeReport("/movies", 12, `{"id":2,"library":"1","path":"/movies/loose.mkv","kind":"movie","size":12}`)
	for _, cand := range []*Report{missing, extra, makeReport("/movies", 10)} {
		if rows, err := CompareReports(base, cand); err == nil || len(rows) != 0 {
			t.Errorf("accepted incomparable live workload %+v", cand.Live)
		}
	}
}

type failedScanDB struct{}

func (failedScanDB) close(context.Context) {}

func (failedScanDB) queryLines(_ context.Context, sql string) ([]string, error) {
	if strings.Contains(sql, "error_message") {
		return []string{"details=diagnostic-marker"}, nil
	}
	return []string{"1"}, nil
}

func TestLiveSummaryCountsFailuresWithoutReportingDiagnostics(t *testing.T) {
	summary, err := collectLiveScanSummary(t.Context(), failedScanDB{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if summary.ScanRunsFailed != 1 || strings.Contains(string(raw), "diagnostic-marker") {
		t.Errorf("expected only the failure count in the report: %s", raw)
	}
}

func TestLiveManifestChecksCopiesOnEachRoot(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "titles.json")
	if err := os.WriteFile(manifest, []byte(`{"movies":[{"id":1,"folder":"Film","files":{"A.mkv":{}}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2"} {
		db := accuracyTestDB{catalog: []string{
			`{"library":"1","path":"/movies/Film/A.mkv","id":"1","kind":"movie","status":"matched"}`,
			fmt.Sprintf(`{"library":"1","path":"/media/movies/Film/A.mkv","id":"%s","kind":"movie","status":"matched"}`, id),
		}}
		r, err := scoreLiveAccuracy(t.Context(), db, manifest, []string{"1"})
		if err != nil {
			t.Fatal(err)
		}
		if r.Movies.scopeMismatch() || (id == "1" && r.Movies.Correct != 1) || (id == "2" && r.Movies.Wrong != 1) {
			t.Errorf("second copy ID %s: %+v", id, r.Movies)
		}
	}
}

type failedCounts struct {
	captureQueryDB
	failOn string
}

var errUnavailableCount = errors.New("count unavailable")

func (db *failedCounts) queryLines(ctx context.Context, sql string) ([]string, error) {
	if strings.Contains(sql, db.failOn) {
		return nil, errUnavailableCount
	}
	return db.captureQueryDB.queryLines(ctx, sql)
}

func TestLivePhasesStopBeforeSubmissionOnMissingBaseline(t *testing.T) {
	db := &failedCounts{failOn: "FROM scan_runs"}
	// No client is required until the baseline succeeds.
	_, err := runLiveScanPhase(t.Context(), LiveConfig{}, nil, db, nil, nil, &LiveReport{})
	if !errors.Is(err, errUnavailableCount) {
		t.Errorf("scan baseline: %v", err)
	}
	err = runLiveNoopPhase(t.Context(), LiveConfig{}, nil, db, nil, []string{"1"}, &LiveReport{})
	if !errors.Is(err, errUnavailableCount) {
		t.Errorf("rescan baseline: %v", err)
	}
}

func TestLiveSummaryErrorsAreNotEmptyCounts(t *testing.T) {
	db := &failedCounts{failOn: "FROM media_files"}
	if _, err := collectLiveScanSummary(t.Context(), db); !errors.Is(err, errUnavailableCount) {
		t.Errorf("scan: %v", err)
	}
	jobs, err := selectedArtworkJobs([]string{"1"})
	if err != nil {
		t.Fatal(err)
	}
	db.failOn = "target_type = 'person'"
	if _, err := collectLiveArtworkSummary(t.Context(), db, "", jobs, 1, 2); !errors.Is(err, errUnavailableCount) {
		t.Errorf("artwork: %v", err)
	}
	db.failOn = "metadata_refresh_attempted_at"
	if _, err := queryPeopleCounts(t.Context(), db); !errors.Is(err, errUnavailableCount) {
		t.Errorf("people: %v", err)
	}
}

func TestLiveRejectsNoTargets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"items":[]}`) }))
	defer srv.Close()
	for _, skip := range []bool{false, true} {
		if ids, err := setupLiveLibraries(t.Context(), LiveConfig{SkipCreate: skip}, newLiveAPIClient(srv.URL)); err == nil || len(ids) > 0 {
			t.Errorf("skip-create=%v accepted empty scan", skip)
		}
	}
}

type artworkScopeDB struct{ captureQueryDB }

func (db *artworkScopeDB) queryLines(ctx context.Context, sql string) ([]string, error) {
	if !strings.Contains(sql, "FROM metadata_image_cache_jobs") {
		return db.captureQueryDB.queryLines(ctx, sql)
	}
	if !strings.Contains(sql, "m.media_folder_id IN (1,2)") {
		return nil, errors.New("artwork query omitted the selected libraries")
	}
	if strings.Contains(sql, "WHERE NOT EXISTS") {
		return []string{"2000000"}, nil
	}
	if !strings.Contains(sql, "to_timestamp(1000000 /") || !strings.Contains(sql, "to_timestamp(2000000 /") {
		return nil, errors.New("artwork query omitted the scan or drain timestamp")
	}
	return []string{"item\tposter\tsucceeded\t2", "episode\tstill\tfailed\t1", "person\tprofile\tsucceeded\t5"}, nil
}

func TestLiveArtworkRequiresAcceptedOrRunningTask(t *testing.T) {
	for _, code := range []int{http.StatusConflict, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		report := &LiveReport{}
		scan := &liveScanScope{libraryIDs: []string{"2", "1"}, startMicros: 1_000_000}
		err := runLiveArtworkPhase(t.Context(), LiveConfig{}, newLiveAPIClient(srv.URL), &artworkScopeDB{}, &liveSampler{}, func(context.Context, string, time.Duration) {}, scan, report)
		srv.Close()
		if code == http.StatusConflict {
			a := report.Artwork
			if err != nil || a == nil || a.NonPersonScope != artworkOutcomeScope || a.NonPersonSucceeded != 2 || a.NonPersonFailed != 1 || a.PersonSucceeded != 5 {
				t.Fatalf("running task: %+v, %v", a, err)
			}
		}
		if code == http.StatusForbidden && (err == nil || report.ArtworkCache != nil) {
			t.Fatalf("rejected trigger gave phase %+v, error %v", report.ArtworkCache, err)
		}
	}
}

func TestCompareLiveArtworkIncludesJobOutcomes(t *testing.T) {
	makeReport := func(succeeded, failed int) *Report {
		return &Report{Kind: ReportKindLive, Live: &LiveReport{
			Workload:     LiveWorkload{FilesSHA256: "same"},
			ArtworkCache: &LivePhaseMetrics{WallS: float64(succeeded)},
			Artwork:      &LiveArtworkSummary{NonPersonScope: artworkOutcomeScope, NonPersonSucceeded: succeeded, NonPersonFailed: failed},
		}}
	}
	base, candidate := makeReport(10, 0), makeReport(8, 2)
	rows, err := CompareReports(base, candidate)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]float64{"Artwork succeeded": -2, "Artwork failed": 2}
	for _, r := range rows {
		if delta, ok := outcomes[r.Metric]; ok && r.Delta == delta && r.DirectionFlag == "worse" {
			delete(outcomes, r.Metric)
		}
	}
	if len(outcomes) != 0 {
		t.Errorf("missing artwork regressions %v in %v", outcomes, rows)
	}
	candidate.Live.Artwork.NonPersonScope = ""
	if _, err := CompareReports(base, candidate); err == nil {
		t.Error("compared selected artwork outcomes with a legacy server total")
	}
	candidate.Live.Artwork = nil
	if _, err := CompareReports(base, candidate); err == nil {
		t.Error("compared artwork costs without candidate outcomes")
	}
}

type noopScanDB struct {
	captureQueryDB
	polls  int
	result string
}

func (db *noopScanDB) queryLines(ctx context.Context, sql string) ([]string, error) {
	if !strings.Contains(sql, "FROM scan_runs") {
		return db.captureQueryDB.queryLines(ctx, sql)
	}
	db.polls++
	// An old failure and cancellation predate this benchmark. Two new
	// completions for library 1 cannot stand in for a result for library 2.
	switch db.polls {
	case 1:
		return []string{"1\t1\t1\t1\t0"}, nil
	case 2:
		return []string{"1\t3\t1\t1\t0"}, nil
	default:
		return []string{"1\t3\t1\t1\t0", db.result}, nil
	}
}

func TestNoopRescanRequiresSuccessForEveryLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer srv.Close()
	for _, tc := range []struct{ status, counts string }{
		{"completed", "2\t1\t0\t0\t0"}, {"failed", "2\t0\t1\t0\t0"}, {"canceled", "2\t0\t0\t1\t0"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			db := &noopScanDB{result: tc.counts}
			report := &LiveReport{}
			err := runLiveNoopPhase(ctx, LiveConfig{PollInterval: time.Millisecond}, newLiveAPIClient(srv.URL), db, &liveSampler{}, []string{"1", "2"}, report)
			if db.polls != 3 {
				t.Errorf("%d snapshots, want baseline and two polls", db.polls)
			}
			if tc.status == "completed" {
				if err != nil || report.NoopRescan == nil {
					t.Fatalf("successful no-op rescan: report %+v, error %v", report.NoopRescan, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.status) || report.NoopRescan != nil {
				t.Fatalf("%s no-op rescan: report %+v, error %v", tc.status, report.NoopRescan, err)
			}
		})
	}
}
