package workmetrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func findQueueGauge(t *testing.T, registry *prometheus.Registry, metricName, queue, state string) (float64, bool) {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != metricName {
			continue
		}
		for _, m := range family.GetMetric() {
			var gotQueue, gotState string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case labelQueue:
					gotQueue = lp.GetValue()
				case "state":
					gotState = lp.GetValue()
				}
			}
			if gotQueue == queue && gotState == state {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestQueueSamplerCollectsImagesDueAndDeferredStates(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	dueAt := now.Add(-15 * time.Minute)
	runningAt := now.Add(-5 * time.Minute)

	s := &QueueSampler{
		samples: map[string]queueSample{
			workloadImages: {
				at:        now,
				available: true,
				states: map[string]queueState{
					stateQueued:   {count: 3, oldest: &dueAt},
					stateDeferred: {count: 7, oldest: nil},
					stateRunning:  {count: 2, oldest: &runningAt},
				},
			},
		},
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(s)

	for state, want := range map[string]float64{
		stateQueued:   3,
		stateDeferred: 7,
		stateRunning:  2,
	} {
		if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, state); !ok || got != want {
			t.Errorf("silo_queue_items{queue=%q,state=%q} = (%v, %v), want (%v, true)", workloadImages, state, got, ok, want)
		}
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateQueued); !ok || got != float64(dueAt.Unix()) {
		t.Errorf("queued oldest = (%v, %v), want (%v, true)", got, ok, float64(dueAt.Unix()))
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateDeferred); ok {
		t.Errorf("deferred oldest unexpectedly exported: %v", got)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateRunning); !ok || got != float64(runningAt.Unix()) {
		t.Errorf("running oldest = (%v, %v), want (%v, true)", got, ok, float64(runningAt.Unix()))
	}

	// When only deferred rows exist, queued depth stays 0 with no oldest timestamp.
	s.samples[workloadImages] = queueSample{
		at:        now,
		available: true,
		states: map[string]queueState{
			stateQueued:   {count: 0, oldest: nil},
			stateDeferred: {count: 4, oldest: nil},
			stateRunning:  {count: 0, oldest: nil},
		},
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateQueued); !ok || got != 0 {
		t.Errorf("deferred-only queued depth = (%v, %v), want (0, true)", got, ok)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_items", workloadImages, stateDeferred); !ok || got != 4 {
		t.Errorf("deferred-only deferred depth = (%v, %v), want (4, true)", got, ok)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateQueued); ok {
		t.Errorf("deferred-only queued oldest unexpectedly exported: %v", got)
	}
	if got, ok := findQueueGauge(t, registry, "silo_queue_oldest_requested_timestamp_seconds", workloadImages, stateDeferred); ok {
		t.Errorf("deferred-only deferred oldest unexpectedly exported: %v", got)
	}
}
