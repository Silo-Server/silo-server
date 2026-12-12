package scanbench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	previousArtwork = `{"state":"idle","last_execution":{"started_at":"2026-01-02T00:00:00.000Z","completed_at":"2026-01-02T00:00:01.000Z","status":"completed"}}`
	runningArtwork  = `{"state":"running","started_at":"2026-01-02T00:01:00.000Z","last_execution":{"started_at":"2026-01-02T00:00:00.000Z","completed_at":"2026-01-02T00:00:01.000Z","status":"completed"}}`
	// Execution begins after the worker reservation and lease acquisition.
	finishedArtwork = `{"state":"idle","last_execution":{"started_at":"2026-01-02T00:01:00.008Z","completed_at":"2026-01-02T00:02:00.000Z","status":"%s"}}`
)

type lateArtworkDB struct {
	artworkScopeDB
	finished atomic.Bool
}

func (db *lateArtworkDB) queryLines(ctx context.Context, sql string) ([]string, error) {
	if strings.Contains(sql, "metadata_image_cache_jobs") && !db.finished.Load() {
		return nil, errors.New("checked the empty queue before backfill produced its jobs")
	}
	return db.artworkScopeDB.queryLines(ctx, sql)
}

func TestArtworkWaitsForTheCurrentTaskBeforeCheckingItsQueue(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "cancelled", "timeout"} { //nolint:misspell // Task execution wire status.
		t.Run(outcome, func(t *testing.T) {
			db := &lateArtworkDB{}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var submitted atomic.Bool
			var reads atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v2/admin/tasks/cache_metadata_images/run", func(w http.ResponseWriter, _ *http.Request) {
				submitted.Store(true)
				_, _ = fmt.Fprint(w, runningArtwork)
			})
			mux.HandleFunc("GET /api/v2/admin/tasks/cache_metadata_images", func(w http.ResponseWriter, _ *http.Request) {
				if !submitted.Load() {
					_, _ = fmt.Fprint(w, previousArtwork)
					return
				}
				switch reads.Add(1) {
				case 1:
					_, _ = fmt.Fprint(w, runningArtwork)
				case 2:
					// An old idle snapshot cannot prove this run completed.
					_, _ = fmt.Fprint(w, previousArtwork)
				default:
					if outcome == "timeout" {
						cancel()
						_, _ = fmt.Fprint(w, runningArtwork)
						return
					}
					db.finished.Store(true)
					_, _ = fmt.Fprintf(w, finishedArtwork, outcome)
				}
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			report := &LiveReport{}
			scan := &liveScanScope{libraryIDs: []string{"2", "1"}, startMicros: 1_000_000}
			err := runLiveArtworkPhase(ctx, LiveConfig{PollInterval: time.Millisecond}, newLiveAPIClient(srv.URL), db, &liveSampler{}, func(context.Context, string, time.Duration) {}, scan, report)
			switch outcome {
			case "completed":
				if err != nil || report.Artwork == nil || report.Artwork.NonPersonSucceeded != 2 {
					t.Fatalf("missing late jobs: %+v, error %v", report.Artwork, err)
				}
			case "timeout":
				if !errors.Is(err, context.Canceled) || report.ArtworkCache != nil {
					t.Fatalf("expected cancellation, got %v and %+v", err, report.ArtworkCache)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), outcome) || report.ArtworkCache != nil {
					t.Fatalf("expected task %s to abort measurement, got %v and %+v", outcome, err, report.ArtworkCache)
				}
			}
		})
	}
}

// The task API truncates timestamps to milliseconds. A very short run
// can start and finish in the same millisecond the previous one ended.
func TestArtworkSameMillisecondCompletion(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusConflict} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			const instant = "2026-01-02T00:00:01.000Z"
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					w.WriteHeader(code)
					if code == http.StatusOK {
						_, _ = fmt.Fprint(w, strings.Replace(runningArtwork, "2026-01-02T00:01:00.000Z", instant, 1))
					}
				case reads.Add(1) <= 2:
					// The first poll still has the old execution, which started earlier.
					_, _ = fmt.Fprint(w, previousArtwork)
				case reads.Load() == 3:
					_, _ = fmt.Fprintf(w, `{"state":"idle","last_execution":{"started_at":%q,"completed_at":%q,"status":"completed"}}`, instant, instant)
				default:
					http.Error(w, "polled past the completed run", http.StatusBadRequest)
				}
			}))
			defer server.Close()
			client := newLiveAPIClient(server.URL)
			before, err := readArtworkTask(t.Context(), client)
			if err != nil {
				t.Fatal(err)
			}
			run, err := startArtworkTask(t.Context(), client, before)
			if err != nil {
				t.Fatal(err)
			}
			if err := waitArtworkTask(t.Context(), client, time.Millisecond, run); err != nil {
				t.Fatal(err)
			}
			if reads.Load() != 3 {
				t.Fatal("accepted the previous execution")
			}
		})
	}
}
