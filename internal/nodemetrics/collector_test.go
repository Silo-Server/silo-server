package nodemetrics

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// A scrape must never wait on sampling. If Collect took a lock the disk prober
// holds, a wedged mount would turn into a scrape timeout that looks like the
// node being down — which is the exact failure this package exists to avoid.
func TestCollectorDoesNotBlockOnAWedgedMount(t *testing.T) {
	f := newDiskFixture(t, "/transcode", "/nfs")
	f.answer("/transcode", fsStats{UsedBytes: 1 << 30, TotalBytes: 10 << 30, FSID: "a:1"})
	f.wedge(t, "/nfs")

	f.sampler.sample(context.Background())
	f.awaitProbes(t, 1) // only /transcode can finish; /nfs is parked

	registry := prometheus.NewRegistry()
	if err := registry.Register(collector{sampler: f.sampler}); err != nil {
		t.Fatalf("register collector: %v", err)
	}
	type result struct {
		families []*dto.MetricFamily
		err      error
	}
	scraped := make(chan result, 1)
	go func() {
		families, err := registry.Gather()
		scraped <- result{families: families, err: err}
	}()
	select {
	case got := <-scraped:
		if got.err != nil {
			t.Fatalf("gather: %v", got.err)
		}
		if len(got.families) == 0 {
			t.Fatal("scrape returned no metrics while a mount was wedged")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scrape blocked behind a wedged mount")
	}
}

// A Prometheus server is a reader like any other. A scrape that took the last
// sample of a resting sampler would graph figures up to a minute old, with
// nothing in them to say so.
func TestScrapeOfARestingSamplerIsFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tree := newProcTree(t)
		tree.writeIdleHost()
		s := newTestSampler(t, tree, nil, Options{Now: time.Now, RestUnread: true})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.Start(ctx)
		time.Sleep(10*time.Minute + 30*time.Second) //nolint:forbidigo // synctest's fake clock: unread, and between two samples.
		synctest.Wait()
		tree.write("loadavg", "3.5 0 0 0/0 0\n")

		registry := prometheus.NewRegistry()
		registry.MustRegister(collector{sampler: s})
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "streamapp_node_load1" {
				continue
			}
			if load := family.GetMetric()[0].GetGauge().GetValue(); load != 3.5 {
				t.Errorf("scraped load %v, want 3.5, the load at the time of the scrape", load)
			}
			return
		}
		t.Error("the scrape has no load")
	})
}
