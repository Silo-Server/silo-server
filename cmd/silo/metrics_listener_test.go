package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func TestMetricsHandlerServesPrometheus(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	newMetricsHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body, err := io.ReadAll(rec.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "# HELP ") {
		t.Fatal("metrics response did not contain Prometheus exposition data")
	}
}

// The queue counts cost fifteen queries every 30 seconds, so they run only
// where a scrape can read them. Without them a scrape succeeds and simply has
// no queue series.
func TestQueueMetricsNeedAListener(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://silo@127.0.0.1:1/silo")
	if err != nil {
		t.Fatal(err)
	}
	pool.Close() // The series exist without a sample.
	scraped := func() bool {
		t.Helper()
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(families, func(family *dto.MetricFamily) bool { return family.GetName() == "silo_queue_sample_available" })
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		// Another run in this process must not scrape these series.
		cancel()
		for deadline := time.After(10 * time.Second); scraped(); {
			select {
			case <-deadline:
				t.Fatal("the queue series outlive their context")
			case <-time.After(time.Millisecond):
			}
		}
	}()
	for _, address := range []string{"", "127.0.0.1:0"} {
		t.Setenv(metricsListenEnv, address)
		startQueueMetrics(ctx, pool)
		if got, want := scraped(), address != ""; got != want {
			t.Errorf("listener %q: queue series scraped: %v, want %v", address, got, want)
		}
	}
}
